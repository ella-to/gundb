package gundb

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"ella.to/gundb/transport"
)

// fakeConn records sent frames. With block set, Send waits until the
// connection is closed, like a peer that stopped reading.
type fakeConn struct {
	frames chan []byte
	block  bool
	closed chan struct{}
}

func newFakeConn(block bool) *fakeConn {
	return &fakeConn{frames: make(chan []byte, 1000), block: block, closed: make(chan struct{})}
}

func (c *fakeConn) Send(ctx context.Context, frame []byte) error {
	if c.block {
		select {
		case <-c.closed:
		case <-ctx.Done():
		}
		return transport.ErrClosed
	}
	c.frames <- append([]byte(nil), frame...)
	return nil
}

func (c *fakeConn) Recv(ctx context.Context) ([]byte, error) {
	select {
	case <-c.closed:
	case <-ctx.Done():
	}
	return nil, transport.ErrClosed
}

func (c *fakeConn) Close() error {
	select {
	case <-c.closed:
		return transport.ErrClosed
	default:
		close(c.closed)
		return nil
	}
}

func (c *fakeConn) RemoteAddr() string { return "fake" }

func newTestPeer(t *testing.T, conn transport.Conn) *peer {
	db := New()
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithCancel(db.ctx)
	t.Cleanup(cancel)
	return &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, outWake: make(chan struct{}, 1), wants: map[string]bool{}}
}

func TestPeerQueueOrderAndBatches(t *testing.T) {
	conn := newFakeConn(false)
	p := newTestPeer(t, conn)
	const n = 250
	for i := range n {
		p.send([]byte(strconv.Itoa(i)))
	}
	if p.out == nil || len(p.out) != n {
		t.Fatalf("queued %d, want %d", len(p.out), n)
	}
	p.db.beat = 50 * time.Millisecond
	go p.writeLoop()

	var got []int
	for len(got) < n {
		frame := <-conn.frames
		var batch []int
		if frame[0] == '[' {
			if err := json.Unmarshal(frame, &batch); err != nil {
				t.Fatal(err)
			}
		} else {
			v, _ := strconv.Atoi(string(frame))
			batch = []int{v}
		}
		if len(batch) > maxBatch {
			t.Fatalf("frame with %d messages, max %d", len(batch), maxBatch)
		}
		got = append(got, batch...)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("message %d is %d: out of order", i, v)
		}
	}
	// A drained queue may keep its array for the next message, but not
	// past a heartbeat: an idle peer holds no queue memory.
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.outMu.Lock()
		out := p.out
		p.outMu.Unlock()
		if out == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle queue still holds %d slots", cap(out))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSlowPeerIsDisconnected(t *testing.T) {
	old := slowPeer
	slowPeer = 50 * time.Millisecond
	defer func() { slowPeer = old }()

	conn := newFakeConn(true)
	p := newTestPeer(t, conn)
	go p.writeLoop()
	for range maxOut + maxBatch + 1 { // more than fits, even after one batch is taken
		p.send([]byte("1"))
	}
	select {
	case <-p.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a peer that stopped reading was not disconnected")
	}
}

// TestSendTimeoutDropsPeer checks that a frame that can't be sent within
// sendTimeout disconnects the peer, and that sends within it don't.
func TestSendTimeoutDropsPeer(t *testing.T) {
	old := sendTimeout
	sendTimeout = 50 * time.Millisecond
	defer func() { sendTimeout = old }()
	db := newDB(t)
	start := func(conn transport.Conn) *peer {
		ctx, cancel := context.WithCancel(db.ctx)
		t.Cleanup(cancel)
		p := &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, outWake: make(chan struct{}, 1), wants: map[string]bool{}}
		go p.writeLoop()
		return p
	}

	fast := newFakeConn(false)
	p := start(fast)
	for i := range 5 { // many sends, each well within the timeout
		p.send([]byte(`{"#":"` + strconv.Itoa(i) + `"}`))
		<-fast.frames
		time.Sleep(20 * time.Millisecond)
	}
	if p.ctx.Err() != nil {
		t.Fatal("a peer that sends in time was dropped")
	}

	stuck := start(newFakeConn(true)) // Send blocks until its context ends
	stuck.send([]byte(`{"#":"x"}`))
	select {
	case <-stuck.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("a peer stuck in Send was not dropped")
	}
}

// TestSlowSubscriberDoesNotDelayWriter checks that a subscriber that stopped
// reading never makes a writer wait, and is disconnected once it is far
// enough behind.
func TestSlowSubscriberDoesNotDelayWriter(t *testing.T) {
	db := New()
	t.Cleanup(func() { db.Close() })
	subscriber := func(conn transport.Conn) *peer {
		ctx, cancel := context.WithCancel(db.ctx)
		t.Cleanup(cancel)
		p := &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, outWake: make(chan struct{}, 1), wants: map[string]bool{}}
		go p.writeLoop()
		p.want("users/alice")
		return p
	}
	stalled := subscriber(newFakeConn(true))
	for range 10 {
		subscriber(&discardConn{*newFakeConn(false)})
	}
	writer := subscriber(&discardConn{*newFakeConn(false)}) // its own acks

	start := time.Now()
	for i := range 3 * maxOut {
		frame := strings.ReplaceAll(putFrame, "1700000000000", strconv.Itoa(1700000000000+i))
		frame = strings.Replace(frame, "J0XPPtCHI", "w"+strconv.Itoa(i), 1)
		msgs, err := readFrame([]byte(frame))
		if err != nil {
			t.Fatal(err)
		}
		db.handle(writer, &msgs[0])
	}
	if took := time.Since(start); took > slowPeer/2 {
		t.Errorf("%d puts took %s with a stalled subscriber", 3*maxOut, took)
	}
	select {
	case <-stalled.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a subscriber twice over its queue was not disconnected")
	}
}
