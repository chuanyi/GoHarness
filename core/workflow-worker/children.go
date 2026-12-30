package workflowworker

import (
	"context"
	"sync"
	"sync/atomic"
)

// ChildRecord is one published subagent child in the run's
// registry. The engine maintains a map keyed by the script-side
// agent() seq.
type ChildRecord struct {
	// Seq is the script-side agent() call sequence (1-based).
	Seq int
	// ChildID is the subagent session id.
	ChildID string
	// handle is the subagent-side Run handle (opaque).
	// We treat it as `any` to avoid a circular import on
	// subagent.Runtime here; the engine wires the dispose path.
	handle any
	// disposeOnce guards idempotent Dispose.
	disposeOnce sync.Once
}

// ChildRegistry tracks published children + pending starts per run.
// It is goroutine-safe: StartChild / DisposeChild can be called from
// any goroutine; the worker goroutine calls EndChild when the
// script reports settlement.
type ChildRegistry struct {
	mu      sync.Mutex
	started atomic.Int64
	byID    map[string]*ChildRecord // ChildID -> record
	bySeq   map[int]*ChildRecord    // Seq -> record
	pending map[int]chan struct{}   // pending starts; closed when fulfilled
}

// NewChildRegistry allocates an empty registry.
func NewChildRegistry() *ChildRegistry {
	return &ChildRegistry{
		byID:    map[string]*ChildRecord{},
		bySeq:   map[int]*ChildRecord{},
		pending: map[int]chan struct{}{},
	}
}

// StartChild records a newly-published child. Returns the new record
// + a channel that the caller closes once the start transaction
// completes (success or failure). Children added here have not yet
// settled.
func (r *ChildRegistry) StartChild(seq int, childID string, handle any) (*ChildRecord, chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := &ChildRecord{Seq: seq, ChildID: childID, handle: handle}
	r.byID[childID] = rec
	r.bySeq[seq] = rec
	done := make(chan struct{})
	r.pending[seq] = done
	r.started.Add(1)
	return rec, done
}

// CompleteStart closes the pending channel for seq, marking the
// start transaction fulfilled.
func (r *ChildRegistry) CompleteStart(seq int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ch, ok := r.pending[seq]; ok {
		close(ch)
		delete(r.pending, seq)
	}
}

// EndChild removes the child from the registry (success or failure).
// Idempotent.
func (r *ChildRegistry) EndChild(childID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.byID[childID]; ok {
		delete(r.byID, childID)
		delete(r.bySeq, rec.Seq)
	}
}

// Started returns the count of published children (lifetime total).
func (r *ChildRegistry) Started() int { return int(r.started.Load()) }

// Active returns a snapshot of currently-tracked children.
// Returns pointers (not values) because ChildRecord contains a sync.Once
// that must never be copied.
func (r *ChildRegistry) Active() []*ChildRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*ChildRecord, 0, len(r.byID))
	for _, rec := range r.byID {
		out = append(out, rec)
	}
	return out
}

// DisposeAll calls fn(handle) for every tracked child, once each.
// Idempotent per child (sync.Once). Used during reapChildren.
func (r *ChildRegistry) DisposeAll(fn func(handle any)) {
	r.mu.Lock()
	recs := make([]*ChildRecord, 0, len(r.byID))
	for _, rec := range r.byID {
		recs = append(recs, rec)
	}
	r.mu.Unlock()
	for _, rec := range recs {
		rec.disposeOnce.Do(func() {
			if rec.handle != nil {
				fn(rec.handle)
			}
		})
	}
}

// AbortController is a shared cancel fan-out used to cancel all
// in-flight children of a run on cancellation. Wraps context's
// cancellable context.
type AbortController struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// NewAbortController allocates a controller with a fresh context
// derived from parent.
func NewAbortController(parent context.Context) *AbortController {
	ctx, cancel := context.WithCancel(parent)
	return &AbortController{ctx: ctx, cancel: cancel}
}

// Signal returns the context observed by all children.
func (a *AbortController) Signal() context.Context { return a.ctx }

// Abort cancels all children observing this controller.
func (a *AbortController) Abort() { a.cancel() }
