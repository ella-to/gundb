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
	return &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, wants: map[string]bool{}}
}

func TestPeerQueueOrderAndBatches(t *testing.T) {
	conn := newFakeConn(false)
	p := newTestPeer(t, conn)
	const n = 250
	p.writing = true // as if a write loop were busy: the queue fills
	for i := range n {
		p.send([]byte(strconv.Itoa(i)))
	}
	if p.out == nil || len(p.out) != n {
		t.Fatalf("queued %d, want %d", len(p.out), n)
	}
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
	// past a sweep: an idle peer holds no queue memory.
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.sweep()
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
	conn := newFakeConn(true)
	p := newTestPeer(t, conn)
	p.db.slowPeer = 50 * time.Millisecond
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
	db := newDB(t)
	db.sendTimeout = 50 * time.Millisecond
	start := func(conn transport.Conn) *peer {
		ctx, cancel := context.WithCancel(db.ctx)
		t.Cleanup(cancel)
		p := &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, wants: map[string]bool{}}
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
		p := &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, wants: map[string]bool{}}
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
	if took := time.Since(start); took > db.slowPeer/2 {
		t.Errorf("%d puts took %s with a stalled subscriber", 3*maxOut, took)
	}
	select {
	case <-stalled.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a subscriber twice over its queue was not disconnected")
	}
}

// TestRepliesFromReadLoop checks that replies the read loop sends itself
// keep their order, and that messages queued for the peer by others while
// a frame is handled are still sent.
func TestRepliesFromReadLoop(t *testing.T) {
	db := newDB(t)
	conn := newScriptConn()
	conn.sent = make(chan []byte, 10_000)
	go db.Attach(t.Context(), conn)
	const n = 500
	others := make(chan struct{})
	go func() { // another goroutine queueing for the peer meanwhile
		defer close(others)
		var p *peer
		for p == nil {
			db.peersMu.Lock()
			for q := range db.peers {
				p = q
			}
			db.peersMu.Unlock()
		}
		for i := range n {
			p.push([]byte(`{"#":"other` + strconv.Itoa(i) + `"}`))
		}
	}()
	for i := range n {
		conn.recv <- []byte(`{"#":"g` + strconv.Itoa(i) + `","get":{"#":"none` + strconv.Itoa(i) + `"}}`)
	}
	<-others
	next, others_ := 0, 0
	deadline := time.After(5 * time.Second)
	for next < n || others_ < n {
		var frame []byte
		select {
		case frame = <-conn.sent:
		case <-deadline:
			t.Fatalf("got %d of %d acks and %d of %d other messages", next, n, others_, n)
		}
		var batch []map[string]any
		if frame[0] == '[' {
			if err := json.Unmarshal(frame, &batch); err != nil {
				t.Fatal(err)
			}
		} else {
			var m map[string]any
			if err := json.Unmarshal(frame, &m); err != nil {
				t.Fatal(err)
			}
			batch = append(batch, m)
		}
		for _, m := range batch {
			if ack, ok := m["@"].(string); ok {
				if ack != "g"+strconv.Itoa(next) {
					t.Fatalf("ack %q, want g%d: out of order", ack, next)
				}
				next++
			} else if id, _ := m["#"].(string); strings.HasPrefix(id, "other") {
				others_++
			}
		}
	}
}

// TestFlushDelayBatches checks that with Options.FlushDelay, messages
// queued close together go out in one frame, after the delay.
func TestFlushDelayBatches(t *testing.T) {
	db := New(Options{FlushDelay: 50 * time.Millisecond})
	t.Cleanup(func() { db.Close() })
	conn := newFakeConn(false)
	ctx, cancel := context.WithCancel(db.ctx)
	t.Cleanup(cancel)
	p := &peer{db: db, conn: conn, ctx: ctx, cancel: cancel, wants: map[string]bool{}}
	start := time.Now()
	for i := range 5 {
		p.push([]byte(strconv.Itoa(i)))
		time.Sleep(5 * time.Millisecond)
	}
	frame := <-conn.frames
	if took := time.Since(start); took < 45*time.Millisecond {
		t.Errorf("sent after %s, before the delay", took)
	}
	if string(frame) != "[0,1,2,3,4]" {
		t.Errorf("frame %s, want the 5 messages in one", frame)
	}
}
