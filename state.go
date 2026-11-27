package gundb

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// stateGen produces HAM states exactly like gun/src/state.js: wall-clock
// milliseconds, plus N/999 when called several times within the same
// millisecond, so states are strictly increasing.
type stateGen struct {
	mu     sync.Mutex
	last   float64
	n      int
	nowMs  func() int64
	lastMs atomic.Int64 // math.Floor(last), read lock-free by Machine
}

func newStateGen() *stateGen {
	return &stateGen{nowMs: func() int64 { return time.Now().UnixMilli() }}
}

func (s *stateGen) Next() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := float64(s.nowMs())
	if s.last < t {
		s.n = 0
		s.last = t
		s.lastMs.Store(int64(t))
		return t
	}
	s.n++
	s.last = t + float64(s.n)/999
	s.lastMs.Store(int64(math.Floor(s.last)))
	return s.last
}

// Machine returns the current HAM machine clock millisecond without taking
// the mutex or advancing the local counter. Used by inbound merges to check
// whether incoming states are in a future millisecond.
func (s *stateGen) Machine() float64 {
	now := s.nowMs()
	if last := s.lastMs.Load(); last > now {
		return float64(last)
	}
	return float64(now)
}
