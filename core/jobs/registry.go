package jobs

import "context"

// JobRegistry is the abstract background-job seam. A concrete
// implementation (e.g. `LocalJobRegistry` in `core/jobs-local`) is
// mounted at startup and consumed via `ctx.jobs`.
//
// All methods that accept an `AgentRef` use it as both the owner
// (for the job's slot accounting + cleanup-on-disposal) and the
// caller (for visibility — list/get/read filter by the caller's
// session). dsh mirrors this dual role via `caller?: Agent`.
//
// Authorization gate: Start returns an error until at least one
// caller has invoked AttachController. The dsh tool-jobs plugin is
// the canonical attacher; without it, every Start fails with the
// verbatim `"background jobs unavailable: no job controller serves
// this agent (load @deepseek-ai/dsh-tool-jobs in its composition)"`
// error so callers can produce a user-meaningful message.
type JobRegistry interface {
	// Start allocates an id, captures the producer's hooks, and
	// returns. The producer's goroutine drives `Done`; the registry
	// observes it and settles the snapshot.
	Start(spec JobStart) (JobID, error)

	// List returns every visible job snapshot for `caller`. The
	// caller sees its own owned jobs plus any unowned jobs.
	List(caller AgentRef) []JobSnapshot

	// Get returns the current snapshot for one visible job. Returns
	// ErrJobNotFound when the id does not exist or is not visible
	// to `caller`.
	Get(id JobID, caller AgentRef) (JobSnapshot, error)

	// Read consumes the ring from the model cursor and advances it to
	// the current total (dsh JobRegistry.read). After settlement the
	// first read also carries the producer's result and marks the job
	// Reported so the completion notice suppresses itself. Returns
	// ErrJobNotFound for invisible ids.
	Read(id JobID, caller AgentRef) (JobRead, error)
	// ReadAt reads retained ring output from an absolute byte offset
	// without moving the model cursor (dsh JobRegistry.readAt): a human
	// observing output (job/follow) never steals bytes from the model
	// or suppresses its completion notice. Returns ErrJobNotFound for
	// invisible ids.
	ReadAt(id JobID, from int64, caller AgentRef) (JobOutputRead, error)

	// Remove drops one settled job's record (dsh JobRegistry.remove) —
	// for a caller that collected the terminal state through its own
	// Wait and never handed the id to the model (a shell tool's
	// foreground call). Errors for a live, unknown or invisible job.
	Remove(id JobID, caller AgentRef) error

	// Kill requests cancellation. Returns "requested" on success
	// (caller transitioned the job into `stopping`) or
	// "already-finished" when the job was terminal. The Cancel
	// hook may be invoked synchronously; the registry does not
	// block on settlement.
	Kill(id JobID, caller AgentRef, reason string) (string, error)

	// Wait blocks until the job settles, the signal cancels, or the
	// timeout fires (returns the snapshot either way; a timeout
	// returns the latest snapshot plus an error). `opt` may be nil
	// to use defaults.
	Wait(id JobID, opt *WaitOption, caller AgentRef) (JobSnapshot, error)

	// OnJobDone subscribes to terminal settlements. The disposer
	// detaches the listener (callers MUST defer dispose before the
	// plugin fiber disposes, otherwise the listener pins the
	// registry). dsh mirror: `JobRegistry.onJobDone`.
	OnJobDone(listener JobDoneListener) (dispose func())

	// OnJobsChanged subscribes to visibility-set mutations (Start,
	// Settle, Kill, owner-cleanup). Same disposal contract.
	OnJobsChanged(listener JobsChangedListener) (dispose func())

	// OnJobOutput subscribes to ring advances (dsh JobEvent `output`).
	OnJobOutput(listener JobOutputListener) (dispose func())

	// AttachController marks a producer-side controller as present.
	// Subsequent Start calls succeed. Multiple controllers may
	// attach (each receives its own disposer). The dsh tool-jobs
	// plugin attaches "tool-jobs"; a future bash / pty-send plugin
	// would attach its own. The returned disposer detaches.
	AttachController(name string) (dispose func())
}

// ensure ctx is referenced even when only used in interface signatures.
var _ = context.Background
