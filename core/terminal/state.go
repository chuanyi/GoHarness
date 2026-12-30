package terminal

import (
	"sync"
)

// record is the internal per-session record (dsh terminal/src/index.ts:82-90).
//
// Held inside TerminalSessionService.sessions; protected by the service's
// single coarse mutex (dsh uses JS single-threaded execution so a lock
// is unnecessary; Go equivalent is one mutex for all internal state).
type record struct {
	ID       TerminalSessionID
	OwnerID  string // agent.ID() — dsh exact Agent reference
	Name     string
	Type     string
	Session  TerminalBackendSession
	activeMu sync.Mutex
	active   TerminalSendOperation // nil when no send in flight
	closing  *closingGate          // nil when not closing
}

// cleanupFailure wraps one backend-reported cleanup failure.
type cleanupFailure struct {
	Err error
}

// closingGate is the close-in-flight promise (dsh index.ts:289 record.closing).
type closingGate struct {
	done chan struct{} // closed when close settled
	err  error         // nil on success; populated when close failed
}

// newClosingGate returns a fresh closing gate.
func newClosingGate() *closingGate {
	return &closingGate{done: make(chan struct{})}
}

// signal closes the gate with the given outcome.
func (g *closingGate) signal(err error) {
	g.err = err
	close(g.done)
}

// wait blocks until the gate signals.
func (g *closingGate) wait() error {
	<-g.done
	return g.err
}
