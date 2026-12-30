package goal

import (
	"sync"
)

// Activation is one session's process-local continuation state (dsh
// goalRuntimeState). It tracks whether the goal-round-driver is
// allowed to enqueue another continuation round.
type Activation struct {
	// Activation is the process-local flag the driver observes at
	// requestDrive time. The driver also reads the durable projection
	// (phase + roundsStarted + maxGoalRounds) — the two are layered:
	// a driver-mismatched state (e.g. disarmed while phase is active)
	// produces no rounds until something re-arms.
	Activation GoalActivation
}

// Runtime is the per-process goal activation cache (dsh GoalService
// `runtimeStates: WeakMap<Session, GoalRuntimeState>`). It is NOT
// persisted; goal/session-start forces disarmed.
type Runtime struct {
	mu    sync.Mutex
	perID map[string]*Activation
}

// NewRuntime builds an empty activation cache.
func NewRuntime() *Runtime {
	return &Runtime{perID: map[string]*Activation{}}
}

// Get returns the activation for one session id, lazy-creating a
// disarmed entry on first access. Always non-nil.
func (r *Runtime) Get(sessionID string) *Activation {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.perID[sessionID]
	if !ok {
		a = &Activation{Activation: ActivationDisarmed}
		r.perID[sessionID] = a
	}
	return a
}

// Set stores the activation flag for one session id.
func (r *Runtime) Set(sessionID string, act GoalActivation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.perID[sessionID]
	if !ok {
		a = &Activation{}
		r.perID[sessionID] = a
	}
	a.Activation = act
}

// Drop forgets the activation for one session id (e.g. session disposed).
// The next Get returns a fresh disarmed entry.
func (r *Runtime) Drop(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.perID, sessionID)
}

// DisarmAll forces every tracked session's activation to disarmed.
// Used by the goal-round-driver's session-start hook (dsh
// agent/session-start forces disarmed across the runtime cache).
func (r *Runtime) DisarmAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.perID {
		a.Activation = ActivationDisarmed
	}
}
