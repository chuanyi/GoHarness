package cordis

import (
	"sync"

	"github.com/petermattis/goid"
)

// goroutineID returns the current goroutine's ID, used to make the scheduler
// lock reentrant so plugin code may call context APIs while it is held.
//
// This reads the runtime's g.goid directly (via petermattis/goid, which
// tracks the runtime layout per Go version) instead of formatting and
// parsing a "goroutine 123 [running]:" stack trace on every Lock/Unlock —
// same category of hack, but a pointer-width read instead of an allocation
// and a string scan on the hot path.
func goroutineID() uint64 {
	return uint64(goid.Get())
}

// sched serializes all state mutations of one context tree. It plays the role
// of the upstream JS event loop: plugin Apply, disposers and event dispatch
// all run while the lock is held, so plugins observe a quiescent world.
//
// The lock is reentrant: plugins are expected to call back into context APIs
// (Plugin, Effect, On, ...) while running under it. Cross-goroutine reentry
// simply waits.
type sched struct {
	mu    sync.Mutex
	cond  *sync.Cond
	owner uint64
	depth int
}

func newSched() *sched {
	s := &sched{}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *sched) Lock() {
	id := goroutineID()
	s.mu.Lock()
	for s.owner != 0 && s.owner != id {
		s.cond.Wait()
	}
	s.owner = id
	s.depth++
	s.mu.Unlock()
}

func (s *sched) Unlock() {
	s.mu.Lock()
	s.depth--
	if s.depth == 0 {
		s.owner = 0
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}
