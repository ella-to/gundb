package gundb

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"ella.to/gundb/transport"
)

// peer is one live connection.
type peer struct {
	db     *DB
	conn   transport.Conn
	origin *outbound       // the configured peer this connection belongs to, if dialled
	rules  context.Context // the connection's context, for the rules and hooks
	id     string          // PeerInfo.PeerID
	ctx    context.Context
	cancel context.CancelFunc

	// Outgoing messages. The queue holds no memory while empty and grows
	// only while messages wait, so idle peers are cheap.
	outMu     sync.Mutex
	out       [][]byte
	outBytes  int           // bytes queued in out
	fullSince time.Time     // when out last filled up, zero while it has room
	outRoom   chan struct{} // closed when a full queue gets room again
	writing   bool          // a write loop is running
	writeFn   func()        // cached p.writeLoop method value, avoiding per-spawn closure alloc
	firstAt   time.Time     // when the oldest queued message was queued, with FlushDelay
	// inFrame is set while the read loop handles a frame: what is queued
	// meanwhile starts no write loop, the read loop sends it after
	// (flushOwn).
	inFrame atomic.Bool
	beatDue atomic.Bool // the sweeper asks for a heartbeat
	sent    atomic.Bool // a frame was sent since the last sweep
	pinging atomic.Bool // a ping is waiting for its pong
	slot    int         // the sweeper's slot; under db.peersMu
	handle  uint32      // in the dup table; set once, before use

	wmu      sync.Mutex  // held while a frame is written to conn
	wbuf     []byte      // the buffer batches are joined in; under wmu
	deadline *time.Timer // closes p if a write takes too long; under wmu

	mu        sync.Mutex
	pid       string
	handshake chan struct{}   // closed once pid is known; nil if not tracked
	wants     map[string]bool // souls the remote asked us for
}

// outbound is a peer we dial and keep re-dialling. Guarded by db.peersMu.
type outbound struct {
	url    string
	mode   PeerMode // which way data flows; set by Connect, never changed
	trying bool     // first dial attempt still in progress
	self   bool     // the URL turned out to be ourselves: stop dialling
	live   *peer    // current connection, if any
	queue  [][]byte // our own writes made while disconnected
}

// maxQueue bounds the writes buffered for a disconnected peer.
const maxQueue = 10_000

// maxOut and maxOutBytes bound the messages queued for a connected peer,
// and maxBatch the messages sent together in one frame. A send that must
// not wait may queue past them, up to twice as much (see push).
const (
	maxOut      = 4096
	maxOutBytes = 4 << 20
	maxBatch    = 100
)

// maxKeptFrame is the largest batch buffer writeLoop keeps for the next
// batch; a larger one is let go.
const maxKeptFrame = 1 << 20

// sendTimeout is how long sending one frame may take before the peer is
// dropped.
var sendTimeout = 30 * time.Second

// slowPeer is how long a peer's queue may stay full before it is dropped.
var slowPeer = 5 * time.Second

// run serves one connection until it closes.
func (db *DB) run(rules context.Context, conn transport.Conn, o *outbound) {
	if rules == nil {
		rules = context.Background()
	}
	ctx, cancel := context.WithCancel(db.ctx)
	p := &peer{db: db, conn: conn, origin: o, rules: rules, id: randomID(16), ctx: ctx, cancel: cancel,
		handshake: make(chan struct{}), wants: map[string]bool{}}
	// Closing the peer is the only way its reads and writes are
	// interrupted: they are given no context to cancel (see readLoop).
	defer context.AfterFunc(rules, p.close)()

	db.peersMu.Lock()
	if db.ctx.Err() != nil {
		db.peersMu.Unlock()
		conn.Close()
		return
	}
	// Close waits for the connection to end. Added under peersMu after
	// the check, so never after Close began to wait: what run starts on
	// db.wg below is then added while the count is above zero.
	db.wg.Add(1)
	defer db.wg.Done()
	db.addPeerLocked(p)
	var queued [][]byte
	if o != nil {
		o.live, o.trying, queued, o.queue = p, false, o.queue, nil
		db.linksChangedLocked()
	}
	db.signalLocked()
	db.peersMu.Unlock()
	db.log.Debug("gundb: peer connected", "peer", conn.RemoteAddr())
	if db.onConnect != nil {
		db.onConnect(p.rules, p.info())
	}

	if o == nil {
		// Like mesh.hi in the reference, the accepting side opens the DAM handshake.
		db.reply(p, &message{Dam: "?", PID: db.pid})
	}
	for _, raw := range queued {
		p.send(raw)
	}
	db.wg.Go(func() { db.resubscribe(p) })
	p.readLoop()

	p.close()
	if pid := p.getPID(); pid != "" {
		db.interestMu.Lock()
		if len(db.left) >= maxLeft {
			clear(db.left)
		}
		db.left[pid] = time.Now()
		db.interestMu.Unlock()
	}
	db.peersMu.Lock()
	db.removePeerLocked(p)
	if o != nil && o.live == p {
		o.live = nil
		db.linksChangedLocked()
	}
	db.signalLocked()
	db.peersMu.Unlock()
	db.unsubscribe(p)
	db.peerGone(p)
	db.log.Debug("gundb: peer disconnected", "peer", conn.RemoteAddr())
	if db.onDisconnect != nil {
		db.onDisconnect(p.rules, p.info())
	}
}

// addPeerLocked and removePeerLocked keep db.peers and its counts.
// Callers hold peersMu.
func (db *DB) addPeerLocked(p *peer) {
	db.peers[p] = struct{}{}
	p.slot = db.nextSlot
	db.nextSlot = (db.nextSlot + 1) % sweepSlots
	db.slots[p.slot][p] = struct{}{}
	db.dup.handles.add(p)
	if p.reads() {
		db.reading++
	}
	if p.writes() {
		db.writing++
	}
}

func (db *DB) removePeerLocked(p *peer) {
	if _, ok := db.peers[p]; !ok {
		return
	}
	delete(db.peers, p)
	delete(db.slots[p.slot], p)
	db.dup.handles.remove(p)
	if p.reads() {
		db.reading--
	}
	if p.writes() {
		db.writing--
	}
}

func (p *peer) info() PeerInfo {
	info := PeerInfo{PeerID: p.id, Remote: p.conn.RemoteAddr()}
	if p.origin != nil {
		info.URL, info.Mode = p.origin.url, p.origin.mode
	}
	return info
}

// sweepSlots is how many groups the sweeper splits peers into: it visits
// one group every heartbeat/sweepSlots, so each peer once per heartbeat,
// and the work is spread over the heartbeat instead of all at once.
const sweepSlots = 10

// sweepPeers runs the timers of every connection, from one goroutine per
// DB instead of tickers and goroutines per connection: see peer.sweep.
func (db *DB) sweepPeers() {
	t := time.NewTicker(db.beat / sweepSlots)
	defer t.Stop()
	var peers []*peer
	for slot := 0; ; slot = (slot + 1) % sweepSlots {
		select {
		case <-db.ctx.Done():
			return
		case <-t.C:
		}
		db.peersMu.Lock()
		peers = peers[:0]
		for p := range db.slots[slot] {
			peers = append(peers, p)
		}
		db.peersMu.Unlock()
		for _, p := range peers {
			p.sweep()
		}
		clear(peers) // keep no peer alive until the next round
	}
}

// ping checks, from its own short-lived goroutine, that the peer still
// answers, and closes the connection if no pong comes back in time.
// Heartbeat frames alone cannot do this: a write to a vanished peer still
// succeeds into the OS buffer, and browser GUN clients send no heartbeats
// to watch for. Every browser and the ws package of Node answer pings on
// their own. The sweeper calls it every heartbeat; no second ping starts
// while one waits.
func (p *peer) ping() {
	pinger, ok := p.conn.(transport.Pinger)
	if !ok || p.pinging.Swap(true) {
		return
	}
	go func() {
		defer p.pinging.Store(false)
		ctx, cancel := context.WithTimeout(p.ctx, p.db.pong)
		err := pinger.Ping(ctx)
		cancel()
		if err != nil && p.ctx.Err() == nil {
			p.db.log.Debug("gundb: peer stopped answering", "peer", p.conn.RemoteAddr(), "err", err)
			p.close()
		}
	}()
}

// readLoop reads frames until the connection closes. Recv and Send get a
// context that is never cancelled: the WebSocket library registers a
// callback on the context of every read and write, which for a
// cancellable context locks its parent and edits its children twice per
// message. Closing the connection (p.close) is what interrupts them.
func (p *peer) readLoop() {
	var msgs []message
	var f frameSync // the puts of a frame share one sync
	for {
		frame, err := p.conn.Recv(context.Background())
		if err != nil {
			if !transport.IsClosed(err) && p.ctx.Err() == nil {
				p.db.log.Debug("gundb: read failed", "peer", p.conn.RemoteAddr(), "err", err)
			}
			return
		}
		msgs, err = readFrameInto(msgs[:0], frame)
		if err != nil {
			p.db.log.Debug("gundb: bad frame", "peer", p.conn.RemoteAddr(), "err", err)
		}
		p.inFrame.Store(true)
		for i := range msgs {
			p.db.handleIn(p, &msgs[i], &f)
		}
		p.db.flush(&f)
		p.inFrame.Store(false)
		p.flushOwn()
		clear(msgs)
		if cap(msgs) > 128 {
			msgs = nil
		}
	}
}

// writeLoop sends what is queued, batching whatever has piled up into one
// JSON array frame the way the reference mesh does, and the heartbeat when
// one is due. It runs only while there is something to send: queueing
// starts it (kickLocked) and it ends once the queue is empty, so an idle
// peer has no goroutine for writing. The read loop sends p's replies
// itself when it can (see flushOwn).
func (p *peer) writeLoop() {
	for {
		p.wmu.Lock()
		batch, beat, wait := p.take()
		var err error
		switch {
		case wait > 0: // Options.FlushDelay: let more pile up
			p.wmu.Unlock()
			time.Sleep(wait)
			continue
		case len(batch) > 0:
			err = p.writeLocked(batch)
		case beat:
			err = p.writeFrameLocked(heartbeat)
		default: // nothing left: take let the loop go
			p.wmu.Unlock()
			return
		}
		p.wmu.Unlock()
		if err != nil {
			p.close()
			return
		}
	}
}

// take returns the next batch to send, or whether a heartbeat is due if
// nothing is queued, or how long to wait for more with Options.FlushDelay.
// With none of these, it marks the write loop as ended.
func (p *peer) take() (batch [][]byte, beat bool, wait time.Duration) {
	p.outMu.Lock()
	defer p.outMu.Unlock()
	if len(p.out) > 0 {
		if d := p.db.flushDelay; d > 0 && len(p.out) < maxBatch {
			if wait := d - time.Since(p.firstAt); wait > 0 {
				return nil, false, wait
			}
		}
		p.beatDue.Store(false) // what is sent now is as good
		return p.nextLocked(), false, 0
	}
	if p.beatDue.Swap(false) {
		return nil, true, 0
	}
	p.writing = false
	return nil, false, 0
}

// flushOwn sends what was queued for p while its read loop handled a
// frame, from the read loop itself if no write is in progress: an ack then
// costs no goroutine. A read loop blocked here stops reading p, which is
// the backpressure p's own replies call for; sendTimeout bounds it.
func (p *peer) flushOwn() {
	p.outMu.Lock()
	empty := len(p.out) == 0
	p.outMu.Unlock()
	if empty {
		return
	}
	if !p.wmu.TryLock() {
		p.outMu.Lock()
		p.kickLocked() // someone is writing: a write loop sends the rest
		p.outMu.Unlock()
		return
	}
	defer p.wmu.Unlock()
	for {
		p.outMu.Lock()
		batch := p.nextLocked()
		p.outMu.Unlock()
		if len(batch) == 0 {
			return
		}
		if err := p.writeLocked(batch); err != nil {
			p.close()
			return
		}
	}
}

// sweep is called for every peer once per heartbeat (see DB.sweepPeers):
// it pings the peer, sends a heartbeat if nothing else was sent since the
// last sweep, and lets go of an idle queue's spare array.
func (p *peer) sweep() {
	p.ping()
	p.outMu.Lock()
	defer p.outMu.Unlock()
	if len(p.out) == 0 && !p.writing {
		p.out = nil
	}
	if !p.sent.Swap(false) {
		p.beatDue.Store(true)
		p.kickLocked()
	}
}

// writeLocked sends batch as one frame. Callers hold wmu, which keeps
// batches in order: each is taken from the queue and sent under it.
func (p *peer) writeLocked(batch [][]byte) error {
	frame := batch[0]
	if len(batch) > 1 {
		// Joined into one buffer, reused from frame to frame: Send does
		// not keep the frame it is given.
		frame = append(p.wbuf[:0], '[')
		for i, raw := range batch {
			if i > 0 {
				frame = append(frame, ',')
			}
			frame = append(frame, raw...)
		}
		frame = append(frame, ']')
		if cap(frame) <= maxKeptFrame {
			p.wbuf = frame
		}
	}
	err := p.writeFrameLocked(frame)
	p.reuse(batch)
	return err
}

// writeFrameLocked sends one frame, closing p if that takes longer than
// sendTimeout. One timer serves every write: none to allocate per frame.
// Callers hold wmu.
func (p *peer) writeFrameLocked(frame []byte) error {
	if p.deadline == nil {
		p.deadline = time.AfterFunc(p.db.sendTimeout, p.close)
	} else {
		p.deadline.Reset(p.db.sendTimeout)
	}
	err := p.conn.Send(context.Background(), frame)
	if !p.deadline.Stop() { // the timer fired: the send took too long
		err = context.DeadlineExceeded
	}
	p.sent.Store(true)
	return err
}

// send queues one encoded message, waiting while the queue is full: for
// the replies to a peer's own requests and for our own writes, where
// waiting slows down whoever sends too fast. A peer that stays backed up
// for slowPeer is disconnected rather than allowed to stall the rest of
// the mesh.
func (p *peer) send(raw []byte) {
	if raw == nil {
		return
	}
	var timeout <-chan time.Time
	for {
		p.outMu.Lock()
		if p.roomLocked() {
			p.queueLocked(raw)
			return
		}
		if p.outRoom == nil {
			p.outRoom = make(chan struct{})
		}
		room := p.outRoom
		p.kickLocked() // even from the read loop: nobody else would make room
		p.outMu.Unlock()
		if timeout == nil {
			t := time.NewTimer(p.db.slowPeer)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-room:
		case <-p.ctx.Done():
			return
		case <-timeout:
			p.db.log.Warn("gundb: peer too slow, disconnecting", "peer", p.conn.RemoteAddr())
			p.close()
			return
		}
	}
}

// push queues one encoded message without ever waiting: for messages from
// other peers passed on to p, so that one slow subscriber never delays a
// writer and the rest of its subscribers. Past the queue's bounds the
// message is still queued, so p misses nothing while it stays connected,
// but p is disconnected once its queue has been full for slowPeer or is
// twice over its bounds.
func (p *peer) push(raw []byte) {
	if raw == nil {
		return
	}
	p.outMu.Lock()
	if !p.roomLocked() {
		now := time.Now()
		if p.fullSince.IsZero() {
			p.fullSince = now
		}
		if now.Sub(p.fullSince) > p.db.slowPeer || len(p.out) >= 2*maxOut || p.outBytes >= 2*maxOutBytes {
			p.outMu.Unlock()
			if p.ctx.Err() == nil {
				p.db.log.Warn("gundb: peer too slow, disconnecting", "peer", p.conn.RemoteAddr())
			}
			p.close()
			return
		}
	}
	p.queueLocked(raw)
}

// roomLocked reports whether the queue is within its bounds. Callers hold
// outMu.
func (p *peer) roomLocked() bool { return len(p.out) < maxOut && p.outBytes < maxOutBytes }

// queueLocked appends raw to the queue, starts a write loop if none runs,
// and unlocks outMu. While the read loop handles a frame it starts none:
// the read loop sends the queue after. inFrame is read under outMu, after
// the append, so flushOwn either sees raw or a write loop is started.
func (p *peer) queueLocked(raw []byte) {
	if len(p.out) == 0 && p.db.flushDelay > 0 {
		p.firstAt = time.Now()
	}
	p.out = append(p.out, raw)
	p.outBytes += len(raw)
	if !p.inFrame.Load() {
		p.kickLocked()
	}
	p.outMu.Unlock()
}

// kickLocked starts a write loop if none is running. Callers hold outMu.
func (p *peer) kickLocked() {
	if !p.writing && p.ctx.Err() == nil {
		p.writing = true
		if p.writeFn == nil {
			p.writeFn = p.writeLoop
		}
		go p.writeFn()
	}
}

// nextLocked takes up to maxBatch queued messages, oldest first. Callers
// hold outMu.
func (p *peer) nextLocked() [][]byte {
	n := min(len(p.out), maxBatch)
	batch := p.out[:n:n]
	for _, raw := range batch {
		p.outBytes -= len(raw)
	}
	if n == len(p.out) {
		batch = p.out[:n] // drained: reuse may give the array back
		p.out = nil
	} else {
		p.out = p.out[n:]
	}
	if p.roomLocked() {
		p.fullSince = time.Time{}
		if p.outRoom != nil {
			close(p.outRoom)
			p.outRoom = nil
		}
	}
	return batch
}

// reuse gives the array of a sent batch back to the queue if the queue is
// still empty, so the next send does not allocate one. The sweeper lets it
// go if the peer stays idle.
func (p *peer) reuse(batch [][]byte) {
	if cap(batch) == 0 || cap(batch) > 256 {
		return
	}
	clear(batch[:cap(batch)]) // let the sent messages go
	p.outMu.Lock()
	if p.out == nil {
		p.out = batch[:0]
	}
	p.outMu.Unlock()
}

// close drops the connection at once, without a closing handshake when the
// transport can, which unblocks the peer's pending Recv and Send.
func (p *peer) close() {
	p.cancel()
	if a, ok := p.conn.(transport.Aborter); ok {
		a.Abort()
		return
	}
	p.conn.Close()
}

func (p *peer) setPID(pid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pid == "" {
		p.pid = pid
		if p.handshake != nil {
			close(p.handshake)
		}
	}
}

// waitPID returns the remote's PID once the handshake gives it, or "" if it
// does not within d.
func (p *peer) waitPID(d time.Duration) string {
	if p.handshake != nil {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-p.handshake:
		case <-t.C:
		case <-p.ctx.Done():
		}
	}
	return p.getPID()
}

func (p *peer) getPID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pid
}

// subSetMapThreshold is the subscriber count past which a subSet adds a
// peer->index map for O(1) removal. Most souls have few subscribers, so
// keeping them in a flat slice avoids a map per soul and makes fan-out
// a contiguous slice copy.
const subSetMapThreshold = 16

type subSet struct {
	peers []*peer
	pos   map[*peer]int // nil while len(peers) <= subSetMapThreshold
}

func (s *subSet) add(p *peer) {
	if s.pos != nil {
		if _, ok := s.pos[p]; ok {
			return
		}
		s.pos[p] = len(s.peers)
		s.peers = append(s.peers, p)
		return
	}
	if slices.Contains(s.peers, p) {
		return
	}
	s.peers = append(s.peers, p)
	if len(s.peers) > subSetMapThreshold {
		s.pos = make(map[*peer]int, len(s.peers))
		for i, q := range s.peers {
			s.pos[q] = i
		}
	}
}

func (s *subSet) remove(p *peer) {
	idx := -1
	if s.pos != nil {
		var ok bool
		if idx, ok = s.pos[p]; !ok {
			return
		}
		delete(s.pos, p)
	} else {
		idx = slices.Index(s.peers, p)
		if idx < 0 {
			return
		}
	}
	last := len(s.peers) - 1
	if idx != last {
		moved := s.peers[last]
		s.peers[idx] = moved
		if s.pos != nil {
			s.pos[moved] = idx
		}
	}
	s.peers[last] = nil
	s.peers = s.peers[:last]
}

func (s *subSet) len() int {
	if s == nil {
		return 0
	}
	return len(s.peers)
}

func (s *subSet) has(p *peer) bool {
	if s.pos != nil {
		_, ok := s.pos[p]
		return ok
	}
	return slices.Contains(s.peers, p)
}

// want records that the remote asked for soul, so it gets later changes.
// It is called from p's own read loop, so it never races with unsubscribe.
func (p *peer) want(soul string) {
	p.mu.Lock()
	known := p.wants[soul]
	if !known {
		p.wants[soul] = true
	}
	p.mu.Unlock()
	if known {
		return
	}
	sh := p.db.subShard(soul)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.subs == nil {
		sh.subs = map[string]*subSet{}
	}
	s := sh.subs[soul]
	if s == nil {
		s = &subSet{}
		sh.subs[soul] = s
	}
	s.add(p)
}

// unsubscribe forgets everything a disconnected peer asked for.
func (db *DB) unsubscribe(p *peer) {
	p.mu.Lock()
	souls := slices.Collect(maps.Keys(p.wants))
	p.mu.Unlock()
	for _, soul := range souls {
		sh := db.subShard(soul)
		sh.mu.Lock()
		if s := sh.subs[soul]; s != nil {
			s.remove(p)
			if len(s.peers) == 0 {
				delete(sh.subs, soul)
			}
		}
		sh.mu.Unlock()
	}
}

// peerSlicePool reuses recipient slices on the hot fan-out path.
var peerSlicePool = sync.Pool{New: func() any { s := make([]*peer, 0, 64); return &s }}

// recipients returns the peers that get changes to the souls in g: those
// that asked for one of them, plus our upstream peers we write to. The
// cost depends on the number of subscribers, not on the number of
// connected peers.
func (db *DB) recipients(g graph) []*peer {
	var stack [8]string
	souls := stack[:0]
	for soul := range g {
		souls = append(souls, soul)
	}
	return db.recipientsSoulsInto(nil, souls)
}

// recipientsSoulsInto appends the peers interested in any soul in souls
// (plus upstream write peers) to dst and returns the deduplicated slice.
func (db *DB) recipientsSoulsInto(dst []*peer, souls []string) []*peer {
	upstream := db.upstream(PeerWrite)
	out := dst
	// Which upstream peers are subscribers already, found under the lock
	// of the souls' shards, so they are not added twice.
	var subscribed [8]bool
	upSeen := subscribed[:0]
	if len(upstream) <= len(subscribed) {
		upSeen = subscribed[:len(upstream)]
	} else {
		upSeen = make([]bool, len(upstream))
	}
	withSubs := 0 // souls with subscribers
	for _, soul := range souls {
		sh := db.subShard(soul)
		sh.mu.Lock()
		if s := sh.subs[soul]; s != nil && len(s.peers) > 0 {
			withSubs++
			if cap(out) < len(out)+len(s.peers)+len(upstream) {
				out = slices.Grow(out, len(s.peers)+len(upstream))
			}
			out = append(out, s.peers...)
			for i, p := range upstream {
				upSeen[i] = upSeen[i] || s.has(p)
			}
		}
		sh.mu.Unlock()
	}
	for i, p := range upstream {
		if !upSeen[i] {
			out = append(out, p)
		}
	}
	if withSubs <= 1 { // the usual case: no set needed to drop duplicates
		return out
	}
	set := make(map[*peer]struct{}, len(out))
	n := 0
	for _, p := range out {
		if _, dup := set[p]; !dup {
			set[p] = struct{}{}
			out[n] = p
			n++
		}
	}
	clear(out[n:])
	return out[:n]
}

// links is what every write needs to know about the peers this DB dialled,
// read without a lock: a snapshot, replaced under peersMu whenever one of
// them connects, leaves or is added (see linksChangedLocked).
type links struct {
	read, write []*peer // connected, by direction; capped, so append copies
	away        bool    // one we write to is disconnected: see queueForAway
}

// linksChangedLocked rebuilds db.links. Callers hold peersMu.
func (db *DB) linksChangedLocked() {
	l := &links{}
	for _, o := range db.outbound {
		switch {
		case o.live != nil:
			if o.flows(PeerRead) {
				l.read = append(l.read, o.live)
			}
			if o.flows(PeerWrite) {
				l.write = append(l.write, o.live)
			}
		case !o.self && o.flows(PeerWrite):
			l.away = true
		}
	}
	l.read, l.write = slices.Clip(l.read), slices.Clip(l.write)
	db.links.Store(l)
}

// upstream returns the connected peers this DB dialled that take part in
// way. The caller must not change the slice's elements; appending is fine.
func (db *DB) upstream(way PeerMode) []*peer {
	if l := db.links.Load(); l != nil {
		switch way {
		case PeerRead:
			return l.read
		case PeerWrite:
			return l.write
		}
	}
	db.peersMu.Lock()
	defer db.peersMu.Unlock()
	var out []*peer
	for _, o := range db.outbound {
		if o.live != nil && o.flows(way) {
			out = append(out, o.live)
		}
	}
	return out
}

// queueForAway keeps raw, a write we relay, for the configured peers we
// write to that are disconnected, so they get it when they are back, as
// they get our own writes. A backup that restarts misses nothing.
func (db *DB) queueForAway(raw []byte) {
	if l := db.links.Load(); l != nil && !l.away {
		return // the usual case: none away, no lock
	}
	db.peersMu.Lock()
	defer db.peersMu.Unlock()
	for _, o := range db.outbound {
		if o.live == nil && !o.self && o.flows(PeerWrite) && len(o.queue) < maxQueue {
			o.queue = append(o.queue, raw)
		}
	}
}

// sendOwn sends a message we created to every peer we write to (only what
// each may read), and queues it for configured peers we write to that are
// currently disconnected. With Options.RouteByInterest it goes only to the
// peers we dialled and those that asked for its nodes, like the writes we
// pass on for other peers.
func (db *DB) sendOwn(m *message, raw []byte) {
	var peers []*peer
	if db.routeByInterest {
		peers = db.recipients(m.Put)
	}
	db.peersMu.Lock()
	if !db.routeByInterest {
		peers = make([]*peer, 0, len(db.peers))
		for p := range db.peers {
			if p.writes() {
				peers = append(peers, p)
			}
		}
	}
	for _, o := range db.outbound {
		if o.live == nil && o.flows(PeerWrite) && len(o.queue) < maxQueue {
			o.queue = append(o.queue, raw)
		}
	}
	db.peersMu.Unlock()
	var memo *fanout
	if db.canRead != nil {
		memo = &fanout{}
	}
	for _, p := range peers {
		db.sendTo(p, m, raw, memo, true)
	}
}
