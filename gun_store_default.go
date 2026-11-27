package gundb

import (
	"context"
	"hash/maphash"
	"iter"
	"math"
	"strings"
	"sync"

	"ella.to/gundb/internal/js"
	"ella.to/gundb/internal/soulindex"
)

// NewMemoryStore returns the in-memory Store that New uses by default.
func NewMemoryStore() Store {
	s := &memoryStore{seed: maphash.MakeSeed()}
	for i := range s.shards {
		s.shards[i].nodes = map[string]*memNode{}
	}
	return s
}

var (
	_ FieldReader    = (*memoryStore)(nil)
	_ LiveReader     = (*memoryStore)(nil)
	_ SoulRangeStore = (*memoryStore)(nil)
	_ ScanStore      = (*memoryStore)(nil)
)

// memNodeMapThreshold is the field count past which a memNode adds a
// field->index map. Most GUN nodes are small, so keeping fields in a flat
// contiguous slice avoids map allocations, keeps key+value+state in one
// cache line, and makes scans and wire encoding linear loops.
const memNodeMapThreshold = 24

type memField struct {
	key   string
	val   val
	state float64
}

type memNode struct {
	soul   string
	fields []memField
	idx    map[string]int // nil while len(fields) <= memNodeMapThreshold
}

func newMemNode(n *Node) *memNode {
	mn := &memNode{
		soul:   n.Soul,
		fields: make([]memField, 0, len(n.Fields)),
	}
	if len(n.Fields) > memNodeMapThreshold {
		mn.idx = make(map[string]int, len(n.Fields))
	}
	for k, v := range n.Fields {
		i := len(mn.fields)
		mn.fields = append(mn.fields, memField{key: k, val: fromValue(v), state: n.States[k]})
		if mn.idx != nil {
			mn.idx[k] = i
		}
	}
	return mn
}

func (n *memNode) find(key string) int {
	if n.idx != nil {
		if i, ok := n.idx[key]; ok {
			return i
		}
		return -1
	}
	for i := range n.fields {
		if n.fields[i].key == key {
			return i
		}
	}
	return -1
}

func (n *memNode) buildIndex() {
	n.idx = make(map[string]int, len(n.fields))
	for i := range n.fields {
		n.idx[n.fields[i].key] = i
	}
}

func (n *memNode) set(key string, v val, state float64) {
	if i := n.find(key); i >= 0 {
		n.fields[i].val = v
		n.fields[i].state = state
		return
	}
	i := len(n.fields)
	n.fields = append(n.fields, memField{key: key, val: v, state: state})
	if n.idx != nil {
		n.idx[key] = i
	} else if len(n.fields) > memNodeMapThreshold {
		n.buildIndex()
	}
}

func (n *memNode) toNode() *Node {
	out := &Node{
		Soul:   n.soul,
		Fields: make(map[string]Value, len(n.fields)),
		States: make(map[string]float64, len(n.fields)),
	}
	for i := range n.fields {
		f := &n.fields[i]
		out.Fields[f.key] = f.val.toValue()
		out.States[f.key] = f.state
	}
	return out
}

// memoryStore keeps nodes in shards by soul, each with its own lock, so
// that writes to different nodes from many cores don't queue on one lock.
type memoryStore struct {
	shards [memShards]memShard
	seed   maphash.Seed

	idxMu sync.Mutex // taken inside a shard's lock, never the other way round
	idx   soulindex.Index
}

const memShards = 256

type memShard struct {
	mu    sync.RWMutex
	nodes map[string]*memNode
	_     [96]byte // a cache line of its own (128 bytes on Apple's cores)
}

func (s *memoryStore) shard(soul string) *memShard {
	return &s.shards[maphash.String(s.seed, soul)%memShards]
}

// added records a new soul in the index. Callers hold its shard's lock
// for writing.
func (s *memoryStore) added(soul string) {
	s.idxMu.Lock()
	s.idx.Add(soul)
	s.idxMu.Unlock()
}

func (s *memoryStore) SoulsBetween(_ context.Context, prefix, from, to string) ([]string, error) {
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	return s.idx.Between(prefix, from, to), nil
}

func (s *memoryStore) Scan(context.Context) iter.Seq2[*Node, error] {
	return func(yield func(*Node, error) bool) {
		for i := range s.shards { // one shard at a time, copied out of its lock
			sh := &s.shards[i]
			sh.mu.RLock()
			nodes := make([]*Node, 0, len(sh.nodes))
			for _, n := range sh.nodes {
				nodes = append(nodes, n.toNode())
			}
			sh.mu.RUnlock()
			for _, n := range nodes {
				if !yield(n, nil) {
					return
				}
			}
		}
	}
}

func (s *memoryStore) Get(_ context.Context, soul string) (*Node, error) {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if n, ok := sh.nodes[soul]; ok {
		return n.toNode(), nil
	}
	return nil, nil
}

func (s *memoryStore) Put(_ context.Context, n *Node) error {
	sh := s.shard(n.Soul)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if _, ok := sh.nodes[n.Soul]; !ok {
		s.added(n.Soul)
	}
	sh.nodes[n.Soul] = newMemNode(n)
	return nil
}

func (s *memoryStore) PutFields(_ context.Context, soul string, changed *Node) error {
	sh := s.shard(soul)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	n, ok := sh.nodes[soul]
	if !ok {
		s.added(soul)
		sh.nodes[soul] = newMemNode(changed)
		return nil
	}
	for k, v := range changed.Fields {
		n.set(k, fromValue(v), changed.States[k])
	}
	return nil
}

func (s *memoryStore) GetFields(_ context.Context, soul string, fields []string) (*Node, error) {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	stored, ok := sh.nodes[soul]
	if !ok {
		return nil, nil
	}
	var n *Node
	for _, k := range fields {
		if i := stored.find(k); i >= 0 {
			if n == nil {
				n = NewNode(soul)
			}
			f := &stored.fields[i]
			n.Set(k, f.val.toValue(), f.state)
		}
	}
	return n, nil
}

// getFieldsOf returns the stored fields of soul that fields names, for a
// merge, without building a list of names first. Never nil.
func (s *memoryStore) getFieldsOf(soul string, fields map[string]Value) *Node {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	stored := sh.nodes[soul]
	n := &Node{Soul: soul, Fields: make(map[string]Value, len(fields)), States: make(map[string]float64, len(fields))}
	if stored == nil {
		return n
	}
	for k := range fields {
		if i := stored.find(k); i >= 0 {
			f := &stored.fields[i]
			n.Fields[k], n.States[k] = f.val.toValue(), f.state
		}
	}
	return n
}

// mergeDirect merges in's fields into soul in place under the shard's write
// lock, avoiding getFieldsOf's copy and a second lock/lookup. Callers hold
// db.mergeLock(soul).
func (s *memoryStore) mergeDirect(
	soul string,
	in *Node,
	machineFloor1 float64,
	recordChanged bool,
) (changedNode *Node, dirty bool, deferred *Node, maxWake float64) {
	if len(in.Fields) == 0 {
		return nil, false, nil, 0
	}
	sh := s.shard(soul)
	sh.mu.Lock()
	mn := sh.nodes[soul]
	for k, iv := range in.Fields {
		state := in.States[k]
		inVal := fromValue(iv)
		var curVal val
		curState := math.Inf(-1)
		idx := -1
		if mn != nil {
			idx = mn.find(k)
			if idx >= 0 {
				curVal = mn.fields[idx].val
				curState = mn.fields[idx].state
			}
		}
		switch r := hamVal(machineFloor1, state, curState, inVal, curVal); r {
		case hamDefer:
			if deferred == nil {
				deferred = NewNode(soul)
			}
			deferred.Set(k, iv, state)
			maxWake = max(maxWake, state)
		case hamIncoming:
			if mn == nil {
				mn = &memNode{
					soul:   soul,
					fields: make([]memField, 0, len(in.Fields)),
				}
				if len(in.Fields) > memNodeMapThreshold {
					mn.idx = make(map[string]int, len(in.Fields))
				}
				sh.nodes[soul] = mn
				s.added(soul)
			}
			if idx >= 0 {
				mn.fields[idx].val = inVal
				mn.fields[idx].state = state
			} else {
				i := len(mn.fields)
				mn.fields = append(mn.fields, memField{key: k, val: inVal, state: state})
				if mn.idx != nil {
					mn.idx[k] = i
				} else if len(mn.fields) > memNodeMapThreshold {
					mn.buildIndex()
				}
			}
			dirty = true
			if recordChanged {
				if changedNode == nil {
					changedNode = NewNode(soul)
				}
				changedNode.Set(k, iv, state)
			}
		}
	}
	sh.mu.Unlock()
	return changedNode, dirty, deferred, maxWake
}

// mergeWire merges a flat slice of wire fields into soul in place under the
// shard's write lock, avoiding both map lookups and Value boxing. Callers
// hold db.mergeLock(soul).
func (s *memoryStore) mergeWire(
	soul string,
	fields []wfield,
	machineFloor1 float64,
	recordChanged bool,
) (changedNode *Node, dirty bool, deferred *Node, maxWake float64) {
	if len(fields) == 0 {
		return nil, false, nil, 0
	}
	sh := s.shard(soul)
	sh.mu.Lock()
	mn := sh.nodes[soul]
	for i := range fields {
		f := &fields[i]
		inVal := f.val
		state := f.state
		var curVal val
		curState := math.Inf(-1)
		idx := -1
		if mn != nil {
			idx = mn.find(f.key)
			if idx >= 0 {
				curVal = mn.fields[idx].val
				curState = mn.fields[idx].state
			}
		}
		switch r := hamVal(machineFloor1, state, curState, inVal, curVal); r {
		case hamDefer:
			if deferred == nil {
				deferred = NewNode(soul)
			}
			deferred.Set(f.key, inVal.toValue(), state)
			maxWake = max(maxWake, state)
		case hamIncoming:
			if mn == nil {
				mn = &memNode{
					soul:   soul,
					fields: make([]memField, 0, len(fields)),
				}
				if len(fields) > memNodeMapThreshold {
					mn.idx = make(map[string]int, len(fields))
				}
				sh.nodes[soul] = mn
				s.added(soul)
			}
			if idx >= 0 {
				mn.fields[idx].val = inVal
				mn.fields[idx].state = state
			} else {
				pos := len(mn.fields)
				mn.fields = append(mn.fields, memField{key: f.key, val: inVal, state: state})
				if mn.idx != nil {
					mn.idx[f.key] = pos
				} else if len(mn.fields) > memNodeMapThreshold {
					mn.buildIndex()
				}
			}
			dirty = true
			if recordChanged {
				if changedNode == nil {
					changedNode = NewNode(soul)
				}
				changedNode.Set(f.key, inVal.toValue(), state)
			}
		}
	}
	sh.mu.Unlock()
	return changedNode, dirty, deferred, maxWake
}

// snapshotFields copies the fields of soul matching q into a flat slice
// under the shard read lock, avoiding map construction for chunked replies.
func (s *memoryStore) snapshotFields(soul string, q *getQuery) []memField {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	n := sh.nodes[soul]
	if n == nil || len(n.fields) == 0 {
		return nil
	}
	if q.Key == "" && q.KeyLex == nil {
		out := make([]memField, len(n.fields))
		copy(out, n.fields)
		return out
	}
	var out []memField
	for i := range n.fields {
		if q.match(n.fields[i].key) {
			out = append(out, n.fields[i])
		}
	}
	return out
}

// copyFieldsInto copies soul's stored fields into dst (avoiding heap
// allocation when dst has enough capacity) and reports whether the node
// exists.
func (s *memoryStore) copyFieldsInto(dst []memField, soul string) ([]memField, bool) {
	sh := s.shard(soul)
	sh.mu.RLock()
	n := sh.nodes[soul]
	if n == nil {
		sh.mu.RUnlock()
		return dst[:0], false
	}
	if cap(dst) < len(n.fields) {
		dst = make([]memField, len(n.fields))
	} else {
		dst = dst[:len(n.fields)]
	}
	copy(dst, n.fields)
	sh.mu.RUnlock()
	return dst, true
}

// getField reads one field without copying the node, for reader.field.
func (s *memoryStore) getField(soul, field string) Value {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if n := sh.nodes[soul]; n != nil {
		if i := n.find(field); i >= 0 {
			return n.fields[i].val.toValue()
		}
	}
	return nil
}

func (s *memoryStore) ListSouls(_ context.Context, prefix string) ([]string, error) {
	var souls []string
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		for soul := range sh.nodes {
			if strings.HasPrefix(soul, prefix) {
				souls = append(souls, soul)
			}
		}
		sh.mu.RUnlock()
	}
	return souls, nil
}

// HasLive implements LiveReader without copying the node.
func (s *memoryStore) HasLive(_ context.Context, soul string, skip []string) (bool, error) {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	n, ok := sh.nodes[soul]
	if !ok {
		return false, nil
	}
	for i := range n.fields {
		f := &n.fields[i]
		if f.val.isLive() && !skipped(skip, f.key) {
			return true, nil
		}
	}
	return false, nil
}

// appendNode appends the wire form of the stored fields of soul that q
// asks for, straight from the store: no copy of the node is made. It
// returns how many fields it wrote, 0 if the node is not stored or has
// none that match, and -1 with b unchanged if the caller must read the
// node instead: it has more than nodeChunk fields (to be sent in chunks),
// or a value that does not encode.
func (s *memoryStore) appendNode(b []byte, soul string, q *getQuery) ([]byte, int) {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	n := sh.nodes[soul]
	if n == nil || len(n.fields) == 0 {
		return b, 0
	}
	start := len(b)
	if q.Key != "" && q.KeyLex == nil { // one field: no need to look at the rest
		i := n.find(q.Key)
		if i < 0 {
			return b, 0
		}
		f := &n.fields[i]
		b = append(b, `{"_":{"#":`...)
		b = js.AppendQuote(b, soul)
		b = append(b, `,">":{`...)
		b = append(js.AppendQuote(b, q.Key), ':')
		b = append(js.AppendNumber(b, f.state), "}},"...)
		b = append(js.AppendQuote(b, q.Key), ':')
		b, err := appendVal(b, f.val)
		if err != nil {
			return b[:start], -1
		}
		return append(b, '}'), 1
	}
	if len(n.fields) > nodeChunk {
		return b, -1
	}
	// The states go straight into b, the values into vals, appended after:
	// one sequential cache-friendly pass over the flat fields slice.
	vp := encodeBufs.Get().(*[]byte)
	defer encodeBufs.Put(vp)
	vals := (*vp)[:0]
	b = append(b, `{"_":{"#":`...)
	b = js.AppendQuote(b, soul)
	b = append(b, `,">":{`...)
	fields := 0
	noFilter := q.Key == "" && q.KeyLex == nil
	for i := range n.fields {
		f := &n.fields[i]
		if !noFilter && !q.match(f.key) {
			continue
		}
		if fields > 0 {
			b = append(b, ',')
		}
		fields++
		b = append(js.AppendQuote(b, f.key), ':')
		b = js.AppendNumber(b, f.state)
		vals = append(js.AppendQuote(append(vals, ','), f.key), ':')
		var err error
		if vals, err = appendVal(vals, f.val); err != nil {
			return b[:start], -1
		}
	}
	if cap(vals) <= maxPooledEncode {
		*vp = vals
	}
	if fields == 0 {
		return b[:start], 0
	}
	b = append(append(append(b, "}}"...), vals...), '}')
	return b, fields
}
