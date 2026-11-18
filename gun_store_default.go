package gundb

import (
	"context"
	"hash/maphash"
	"iter"
	"strings"
	"sync"

	"ella.to/gundb/internal/js"
	"ella.to/gundb/internal/soulindex"
)

// NewMemoryStore returns the in-memory Store that New uses by default.
func NewMemoryStore() Store {
	s := &memoryStore{seed: maphash.MakeSeed()}
	for i := range s.shards {
		s.shards[i].nodes = map[string]*Node{}
	}
	return s
}

var (
	_ FieldReader    = (*memoryStore)(nil)
	_ LiveReader     = (*memoryStore)(nil)
	_ SoulRangeStore = (*memoryStore)(nil)
	_ ScanStore      = (*memoryStore)(nil)
)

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
	nodes map[string]*Node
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
				nodes = append(nodes, n.Clone())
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
		return n.Clone(), nil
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
	sh.nodes[n.Soul] = n.Clone()
	return nil
}

func (s *memoryStore) PutFields(_ context.Context, soul string, changed *Node) error {
	sh := s.shard(soul)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	n, ok := sh.nodes[soul]
	if !ok {
		s.added(soul)
		sh.nodes[soul] = changed.Clone()
		return nil
	}
	for k, v := range changed.Fields {
		n.Set(k, v, changed.States[k])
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
		if v, ok := stored.Fields[k]; ok {
			if n == nil {
				n = NewNode(soul)
			}
			n.Set(k, v, stored.States[k])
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
		if v, ok := stored.Fields[k]; ok {
			n.Fields[k], n.States[k] = v, stored.States[k]
		}
	}
	return n
}

// getField reads one field without copying the node, for reader.field.
func (s *memoryStore) getField(soul, field string) Value {
	sh := s.shard(soul)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if n := sh.nodes[soul]; n != nil {
		return n.Fields[field]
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
	return ok && HasLiveField(n, skip), nil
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
	if n == nil {
		return b, 0
	}
	start := len(b)
	if q.Key != "" && q.KeyLex == nil { // one field: no need to look at the rest
		v, ok := n.Fields[q.Key]
		if !ok {
			return b, 0
		}
		b = append(b, `{"_":{"#":`...)
		b = js.AppendQuote(b, soul)
		b = append(b, `,">":{`...)
		b = append(js.AppendQuote(b, q.Key), ':')
		b = append(js.AppendNumber(b, n.States[q.Key]), "}},"...)
		b = append(js.AppendQuote(b, q.Key), ':')
		b, err := appendValue(b, v)
		if err != nil {
			return b[:start], -1
		}
		return append(b, '}'), 1
	}
	if len(n.Fields) > nodeChunk {
		return b, -1
	}
	// The states go straight into b, the values into vals, appended after:
	// one pass over the fields.
	vp := encodeBufs.Get().(*[]byte)
	defer encodeBufs.Put(vp)
	vals := (*vp)[:0]
	b = append(b, `{"_":{"#":`...)
	b = js.AppendQuote(b, soul)
	b = append(b, `,">":{`...)
	fields := 0
	for k, v := range n.Fields {
		if !q.match(k) {
			continue
		}
		if fields > 0 {
			b = append(b, ',')
		}
		fields++
		b = append(js.AppendQuote(b, k), ':')
		b = js.AppendNumber(b, n.States[k])
		vals = append(js.AppendQuote(append(vals, ','), k), ':')
		var err error
		if vals, err = appendValue(vals, v); err != nil {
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
