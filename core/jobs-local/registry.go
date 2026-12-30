// Package jobs_local is the Go port of @deepseek-ai/dsh-jobs-local:
// a process-local implementation of the JobRegistry seam. Lives in
// the same in-memory address space as the rest of go-harness; no
// IPC. The registry owns the full lifecycle:
//
//   - Start: validate, allocate id, capture producer hooks, pump the
//     producer's pull sources into the job's output ring, observe the
//     done channel on a goroutine, settle on close.
//   - Output ring (dsh 0.1.7): one bounded stream per job at absolute
//     UTF-8 byte offsets. The model consumes it through a registry-kept
//     cursor (Read); observers read at their own offsets (ReadAt) and
//     never disturb the model.
//   - Settle: first-wins atomic transition; record detail/result/
//     finishedAt; release Wait() callers (reporting `awaited`);
//     broadcast OnJobsChanged; dispatch OnJobDone; announce the final
//     ring total.
//   - Kill: claim stopping once, then call cancel outside all locks.
//     Settlement follows via the goroutine, merging the reason into
//     the killed detail.
//
// Concurrency model:
//
//   - registry.mu protects reservations, tasks, order, counters, controllers and closure.
//   - per-task trackedTask.mu protects the snapshot fields and ring.
//   - settle is single-shot via sync.Once (no double-settlement).
//
// Goroutine budget: one settle goroutine per job plus one pump
// goroutine for jobs with output sources; both exit after settlement.
package jobs_local

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/jobs"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "jobs-local"

// Defaults mirror dsh jobs-local.
const (
	DefaultMaxConcurrentJobsPerOwner       = 10
	DefaultRetainBytes               int64 = 256 * 1024
	DefaultSettledRetainBytes        int64 = 16 * 1024
	DefaultPumpPollMs                      = 150
)

// Config is the deployment-time knob (dsh LocalJobRegistry.Config).
// All fields optional; missing config falls back to defaults.
type Config struct {
	MaxConcurrentJobsPerOwner int
	// RetainBytes is the live ring retention per job.
	RetainBytes int64
	// SettledRetainBytes is the ring retention kept after settlement.
	SettledRetainBytes int64
	// PumpPollMs is the pull-source poll interval.
	PumpPollMs int
}

// LocalJobRegistry is the in-memory JobRegistry implementation.
// Exported under `LoaderName` so the cordis loader registers the
// plugin. Tests construct one directly.
type LocalJobRegistry struct {
	ctx    *cordis.Context
	agents *agent.AgentRegistry
	cfg    Config

	mu          sync.Mutex
	tasks       map[jobs.JobID]*trackedTask
	order       []jobs.JobID
	counters    map[jobs.JobKind]int
	controllers map[string]int

	maxConcurrentPerOwner int
	retainBytes           int64
	settledRetainBytes    int64
	pumpPoll              time.Duration

	listenerMu       sync.Mutex
	nextListener     int
	doneListeners    map[int]jobs.JobDoneListener
	changedListeners map[int]jobs.JobsChangedListener
	outputListeners  map[int]jobs.JobOutputListener

	closed  bool
	pending map[jobs.JobID]*reservation
}

// Protected by registry.mu. Reservations count against capacity but
// only Kill and lifecycle cleanup can address them before publication.
type reservation struct {
	owner            string
	killed, disposed bool
	reason           string
}

// NewLocalRegistry creates a registry directly (tests + the plugin).
// Plugin-time construction routes through `Plugin()` instead so
// cordis sees the service key.
func NewLocalRegistry(ctx *cordis.Context, agents *agent.AgentRegistry, cfg Config) *LocalJobRegistry {
	if cfg.MaxConcurrentJobsPerOwner <= 0 {
		cfg.MaxConcurrentJobsPerOwner = DefaultMaxConcurrentJobsPerOwner
	}
	if cfg.RetainBytes <= 0 {
		cfg.RetainBytes = DefaultRetainBytes
	}
	if cfg.SettledRetainBytes <= 0 {
		cfg.SettledRetainBytes = DefaultSettledRetainBytes
	}
	if cfg.PumpPollMs <= 0 {
		cfg.PumpPollMs = DefaultPumpPollMs
	}
	r := &LocalJobRegistry{
		ctx:                   ctx,
		agents:                agents,
		cfg:                   cfg,
		pending:               map[jobs.JobID]*reservation{},
		tasks:                 map[jobs.JobID]*trackedTask{},
		counters:              map[jobs.JobKind]int{},
		controllers:           map[string]int{},
		maxConcurrentPerOwner: cfg.MaxConcurrentJobsPerOwner,
		retainBytes:           cfg.RetainBytes,
		settledRetainBytes:    cfg.SettledRetainBytes,
		pumpPoll:              time.Duration(cfg.PumpPollMs) * time.Millisecond,
		doneListeners:         map[int]jobs.JobDoneListener{},
		changedListeners:      map[int]jobs.JobsChangedListener{},
		outputListeners:       map[int]jobs.JobOutputListener{},
	}
	if ctx != nil {
		// Effect-scoped teardown: when the plugin fiber disposes,
		// cancel every live job and let settle goroutines exit
		// cleanly.
		_ = ctx.Effect(func() (func() error, error) {
			return func() error { r.Dispose(); return nil }, nil
		})
		// Owner cleanup (dsh ensureOwnerCleanup): a Go agent's context is
		// not a disposable fiber, so its lifecycle end is agent/disposed.
		_, _ = cordis.OnWithOptions(ctx, agent.AgentDisposed, cordis.ListenerOptions{Global: true},
			func(p agent.DisposedPayload) { r.disposeOwned(p.AgentID) })
	}
	return r
}

// agentRegistry resolves the agents service; jobs-local may mount before
// it, so the lookup is lazy.
func (r *LocalJobRegistry) agentRegistry() *agent.AgentRegistry {
	if r.agents != nil {
		return r.agents
	}
	if r.ctx != nil {
		agents, _ := cordis.GetAs[*agent.AgentRegistry](r.ctx, "agents")
		return agents
	}
	return nil
}

// disposeOwned cancels every live job owned by a disposed agent, awaits
// their settlement and drops the records (dsh disposeOwned). Settlement
// announces cause `teardown`, so no completion notice addresses the
// gone owner. The wait runs off the disposal path.
func (r *LocalJobRegistry) disposeOwned(owner string) {
	if owner == "" {
		return
	}
	r.mu.Lock()
	for _, p := range r.pending {
		if p.owner == owner {
			p.disposed = true
		}
	}
	var owned []*trackedTask
	for _, id := range r.order {
		if t := r.tasks[id]; t != nil && t.ownerSession == owner {
			owned = append(owned, t)
		}
	}
	r.mu.Unlock()

	if len(owned) == 0 {
		return
	}
	for _, t := range owned {
		r.stop(t, "owner disposed", true)
	}
	r.dropAfterSettlement(owned)
}

func (r *LocalJobRegistry) dropAfterSettlement(owned []*trackedTask) {
	go func() {
		for _, t := range owned {
			<-t.settleCh
		}
		r.drop(owned)
	}()
}

// Claim cancellation before calling out. A reentrant Kill or Dispose
// may upgrade the cause to teardown but cannot invoke the hook twice.
func (r *LocalJobRegistry) stop(t *trackedTask, reason string, teardown bool) string {
	result, claimed := t.claimStop(reason, teardown)
	if claimed {
		r.invokeCancel(t, reason)
	}
	return result
}

func (t *trackedTask) claimStop(reason string, teardown bool) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if isTerminal(t.status) {
		return "already-finished", false
	}
	if teardown {
		t.settleCause = "teardown"
	}
	if t.status == jobs.JobStatusStopping {
		return "requested", false
	}
	if !teardown {
		t.killReason = reason
		t.settleCause = "kill"
	}
	t.status = jobs.JobStatusStopping
	return "requested", true
}

func (r *LocalJobRegistry) invokeCancel(t *trackedTask, reason string) {
	if err := safeCancel(t, reason); err != nil {
		r.warn("jobs: cancel threw; job record forced failed and work may be orphaned", "job", string(t.id), "error", err)
		r.settle(t, jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: fmt.Sprintf("cancel threw; work may be orphaned: %v", err)}, "kill")
	} else if !isTerminal(t.snapshot().Status) {
		r.broadcastChanged(r.ownerOf(t))
	}
}

func safeCancel(t *trackedTask, reason string) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("%v", rec)
		}
	}()
	if t.cancel != nil {
		t.cancel(reason)
	}
	return nil
}

// drop removes settled records and announces each removal (dsh drop).
func (r *LocalJobRegistry) drop(tasks []*trackedTask) {
	for _, t := range tasks {
		r.mu.Lock()
		if r.tasks[t.id] != t {
			r.mu.Unlock()
			continue
		}
		delete(r.tasks, t.id)
		for i, oid := range r.order {
			if oid == t.id {
				r.order = append(r.order[:i], r.order[i+1:]...)
				break
			}
		}
		r.mu.Unlock()
		r.broadcastChanged(r.ownerOf(t))
	}
}

// Start allocates an id, captures the producer's hooks, and returns.
// See `core/jobs.JobRegistry.Start` for the full contract.
func (r *LocalJobRegistry) Start(spec jobs.JobStart) (jobs.JobID, error) {
	var owner string
	if spec.Owner != nil {
		owner = spec.Owner.ID()
	}
	id, p, err := r.reserve(spec, owner)
	if err != nil {
		return "", err
	}
	// Also roll back on a starter panic, without swallowing it.
	committed := false
	defer func() {
		if !committed {
			r.mu.Lock()
			delete(r.pending, id)
			r.mu.Unlock()
		}
	}()
	// Reserve before checking liveness: disposal either removed the
	// agent already or will see this reservation (or the committed job).
	if spec.Owner != nil {
		if agents := r.agentRegistry(); agents != nil {
			if _, live := agents.Get(owner); !live {
				return "", fmt.Errorf("session %q has no live agent (background job owner must be live)", owner)
			}
		}
	}
	t := newTrackedTask(id, spec, owner)
	hooks := spec.Run(&producerHandle{r: r, t: t})
	if hooks.Err != nil {
		return "", hooks.Err
	}
	r.mu.Lock()
	delete(r.pending, id)
	t.mu.Lock()
	t.bindHooks(hooks)
	t.registered = true
	t.mu.Unlock()
	r.tasks[id] = t
	r.order = append(r.order, id)
	closed := r.closed
	reason := p.reason
	if closed {
		reason = "registry disposed"
	} else if p.disposed {
		reason = "owner disposed"
	}
	stopping := closed || p.disposed || p.killed
	if stopping {
		t.claimStop(reason, closed || p.disposed)
	}
	committed = true
	r.mu.Unlock()

	r.broadcastChanged(spec.Owner)
	stopPump := make(chan struct{})
	var pumpDone chan struct{}
	if !closed && len(t.sources) > 0 {
		pumpDone = make(chan struct{})
		go r.pump(t, stopPump, pumpDone)
	}
	go r.observe(t, stopPump, pumpDone)
	if stopping {
		r.invokeCancel(t, reason)
	}
	if closed {
		r.shutdown(t)
	}
	if p.disposed {
		r.dropAfterSettlement([]*trackedTask{t})
	}
	return id, nil
}

func (r *LocalJobRegistry) reserve(spec jobs.JobStart, owner string) (jobs.JobID, *reservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return "", nil, fmt.Errorf("jobs: registry disposed")
	}
	if len(r.controllers) == 0 {
		return "", nil, fmt.Errorf("background jobs unavailable: no job controller serves this agent (load @deepseek-ai/dsh-tool-jobs in its composition)")
	}
	if err := validateSpec(spec); err != nil {
		return "", nil, err
	}
	// Per-owner concurrent cap — only counts LIVE (non-terminal) jobs.
	// Settled jobs occupy map space but free their slot.
	if spec.Owner != nil {
		live := 0
		for _, p := range r.pending {
			if p.owner == owner {
				live++
			}
		}
		for _, t := range r.tasks {
			if t.ownerSession != owner {
				continue
			}
			t.mu.Lock()
			terminal := isTerminal(t.status)
			t.mu.Unlock()
			if !terminal {
				live++
			}
		}
		if live >= r.maxConcurrentPerOwner {
			return "", nil, fmt.Errorf(
				"background job limit reached for this owner (limit: %d); use job_kill to stop an unneeded job, wait for it to finish, then retry",
				r.maxConcurrentPerOwner)
		}
	}
	r.counters[spec.Kind]++
	count := r.counters[spec.Kind]
	id, err := jobs.NewJobID(fmt.Sprintf("%s-%d", spec.Kind, count))
	if err != nil {
		return "", nil, fmt.Errorf("jobs: counter overflow: %w", err)
	}
	p := &reservation{owner: owner}
	r.pending[id] = p
	return id, p, nil
}

func validateSpec(spec jobs.JobStart) error {
	if spec.Label == "" {
		return fmt.Errorf("invalid job label: expected a non-empty string")
	}
	if spec.Kind == "" {
		return fmt.Errorf("invalid job kind: expected a non-empty string")
	}
	if spec.OutputLimitBytes < 0 {
		return fmt.Errorf("invalid outputLimitBytes: expected a positive safe integer, got %d", spec.OutputLimitBytes)
	}
	if spec.Run == nil {
		return fmt.Errorf("jobs: Run is required")
	}
	return nil
}

// pump copies the task's pull sources into its ring every pumpPoll
// until stop closes, then drains once more (dsh jobs-local startPump).
// A lossy source read lands as a gap chunk; each source's spill file is
// recorded on every read.
func (r *LocalJobRegistry) pump(t *trackedTask, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	cursors := make([]int64, len(t.sources))
	drain := func() {
		for i, src := range t.sources {
			read := safeSourceRead(src, cursors[i])
			cursors[i] = read.Next
			t.mu.Lock()
			t.spillPaths[i] = read.SpillPath
			t.mu.Unlock()
			r.appendRing(t, read.Text, src.Channel, read.Lossy)
		}
	}
	ticker := time.NewTicker(r.pumpPoll)
	defer ticker.Stop()
	for {
		drain()
		select {
		case <-stop:
			drain()
			return
		case <-ticker.C:
		}
	}
}

// safeSourceRead contains a panicking source: it reads as exhausted.
func safeSourceRead(src jobs.JobOutputSource, from int64) (read jobs.SourceRead) {
	defer func() {
		if rec := recover(); rec != nil {
			read = jobs.SourceRead{Next: from}
		}
	}()
	if src.Read == nil {
		return jobs.SourceRead{Next: from}
	}
	return src.Read(from)
}

// appendRing appends one chunk to a live task's ring and announces the
// advance. Appends against a settled task are dropped.
func (r *LocalJobRegistry) appendRing(t *trackedTask, text, channel string, gap bool) {
	t.mu.Lock()
	if isTerminal(t.status) || !t.ring.append(text, channel, gap, r.retainBytes) {
		t.mu.Unlock()
		return
	}
	total, registered := t.ring.total, t.registered
	t.mu.Unlock()
	// A write staged inside the starter is announced by registration.
	if registered {
		r.broadcastOutput(t.id, t.ownerSession, total)
	}
}

// producerHandle is the JobHandle face handed to JobStart.Run.
type producerHandle struct {
	r *LocalJobRegistry
	t *trackedTask
}

func (h *producerHandle) ID() jobs.JobID { return h.t.id }

// Append adds one producer chunk; against a settled job it is dropped
// with a warning (dsh appendRing writer 'producer').
func (h *producerHandle) Append(text, channel string) {
	if channel == "" {
		channel = jobs.ChannelStdout
	}
	if isTerminal(h.t.snapshot().Status) {
		h.r.warn("jobs: append to settled job dropped", "job", string(h.t.id))
		return
	}
	h.r.appendRing(h.t, text, channel, false)
}

// UpdateProgress replaces the live progress line (dsh updateProgress);
// a write against a settled job is dropped with a warning.
func (h *producerHandle) UpdateProgress(line string) {
	t := h.t
	t.mu.Lock()
	if isTerminal(t.status) {
		t.mu.Unlock()
		h.r.warn("jobs: progress update on settled job dropped", "job", string(t.id))
		return
	}
	t.progress = line
	registered := t.registered
	t.mu.Unlock()
	if registered {
		h.r.broadcastChanged(h.r.ownerOf(t))
	}
}

func (r *LocalJobRegistry) warn(msg string, args ...any) {
	if r.ctx != nil {
		r.ctx.Logger().Warn(msg, args...)
	}
}

// ownerOf is the owner reference for a task's announcements (nil when
// unowned).
func (r *LocalJobRegistry) ownerOf(t *trackedTask) jobs.AgentRef {
	if t.ownerSession == "" {
		return nil
	}
	return r.ownerRef(t.ownerSession)
}

// observe blocks on the producer's Done channel, waits for the pump's
// final drain, and settles the task.
func (r *LocalJobRegistry) observe(t *trackedTask, stopPump chan struct{}, pumpDone <-chan struct{}) {
	var outcome jobs.JobOutcome
	var ok bool
	select {
	case outcome, ok = <-t.done:
	case <-t.settleCh:
		close(stopPump)
		return
	}
	if !ok {
		// Producer closed the channel without sending (shouldn't
		// happen per JobHooks contract, but guard the goroutine).
		outcome = jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: "producer closed Done without a JobOutcome"}
	}
	close(stopPump)
	if pumpDone != nil {
		<-pumpDone
	}
	r.settle(t, outcome, "producer")
}

// settle performs the first-wins atomic transition, releases waiters,
// then announces the settlement (dsh LocalJobRegistry.settle).
func (r *LocalJobRegistry) settle(t *trackedTask, outcome jobs.JobOutcome, cause string) {
	var total int64
	won := false
	var remove bool
	t.settledOnce.Do(func() {
		won = true
		t.mu.Lock()
		t.status = outcome.Status
		// A killed settlement carries the recorded kill reason in its
		// detail, producer facts first. A job that outran its kill keeps
		// the producer detail alone.
		switch {
		case outcome.Status == jobs.JobStatusKilled && t.killReason != "":
			if outcome.Detail != "" {
				t.detail = outcome.Detail + "; " + t.killReason
			} else {
				t.detail = t.killReason
			}
		case outcome.Detail != "":
			t.detail = outcome.Detail
		}
		t.progress = ""
		t.result = outcome.Output
		t.finishedAt = time.Now().UnixMilli()
		if t.settleCause == "" {
			t.settleCause = cause
		}
		// A settlement that releases a live wait is delivered through
		// that wait's own result.
		t.awaited = t.waiters > 0
		if t.foreground != nil {
			// A foreground owner survives both cancellation and gaps between waits.
			t.reported, remove = t.foreground.Settle()
		}
		if t.awaited {
			t.reported = true
		}
		// Settlement ends the stream: trim to the settled cap, but never
		// below the bytes the model cursor has not consumed.
		keep := r.settledRetainBytes
		if unread := t.ring.total - t.modelCursor; unread > keep {
			keep = unread
		}
		t.ring.trim(keep)
		total = t.ring.total
		t.mu.Unlock()
		close(t.settleCh)
	})
	if !won {
		return
	}
	snap := t.snapshot()
	var owner jobs.AgentRef
	if t.ownerSession != "" {
		owner = r.ownerRef(t.ownerSession)
	}
	r.broadcastChanged(owner)
	r.dispatchDone(snap, owner)
	// The ring's stream ends with settlement.
	r.broadcastOutput(t.id, t.ownerSession, total)
	if remove {
		r.drop([]*trackedTask{t})
	}
}

// ownerRef resolves an owner session to its live agent when the agent
// registry is mounted, else a bare id reference.
func (r *LocalJobRegistry) ownerRef(session string) jobs.AgentRef {
	if agents := r.agentRegistry(); agents != nil {
		if a, ok := agents.Get(session); ok {
			return a
		}
	}
	return sessionRef(session)
}

// sessionRef is an id-only AgentRef.
type sessionRef string

func (s sessionRef) ID() string { return string(s) }

// List returns every visible snapshot for the caller in registration
// order. Visible = the caller's own jobs + unowned jobs.
func (r *LocalJobRegistry) List(caller jobs.AgentRef) []jobs.JobSnapshot {
	if caller != nil {
		caller = sessionRef(caller.ID())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]jobs.JobSnapshot, 0, len(r.tasks))
	for _, id := range r.order {
		t, ok := r.tasks[id]
		if !ok {
			continue
		}
		snap := t.snapshot()
		if visibleTo(snap, caller) {
			out = append(out, snap)
		}
	}
	return out
}

// lookup returns a visible task or ErrJobNotFound.
func (r *LocalJobRegistry) lookup(id jobs.JobID, caller jobs.AgentRef) (*trackedTask, error) {
	r.mu.Lock()
	t, ok := r.tasks[id]
	r.mu.Unlock()
	if !ok || !visibleTo(t.snapshot(), caller) {
		// dsh wording: "unknown job <id>" (the sentinel stays matchable).
		return nil, fmt.Errorf("unknown job %s: %w", id, jobs.ErrJobNotFound)
	}
	return t, nil
}

// Get returns the current snapshot. ErrJobNotFound for invisible ids.
func (r *LocalJobRegistry) Get(id jobs.JobID, caller jobs.AgentRef) (jobs.JobSnapshot, error) {
	t, err := r.lookup(id, caller)
	if err != nil {
		return jobs.JobSnapshot{}, err
	}
	return t.snapshot(), nil
}

// Read consumes the ring from the model cursor (dsh readJob); the
// result rides the first read after settlement, which also marks the
// job reported. A terminal read trims the ring to the settled cap.
func (r *LocalJobRegistry) Read(id jobs.JobID, caller jobs.AgentRef) (jobs.JobRead, error) {
	t, err := r.lookup(id, caller)
	if err != nil {
		return jobs.JobRead{}, err
	}
	t.mu.Lock()
	read := t.ring.readFrom(t.modelCursor)
	t.modelCursor = t.ring.total
	result := ""
	if isTerminal(t.status) {
		if !t.resultDelivered {
			result = t.result
			t.resultDelivered = true
		}
		t.reported = true
		t.ring.trim(r.settledRetainBytes)
	}
	snap := t.snapshotLocked()
	t.mu.Unlock()
	text := jobs.RenderModelDelta(read.Chunks, read.Lossy, snap.SpillPaths)
	if result != "" {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += result
	}
	return jobs.JobRead{Chunks: read.Chunks, Lossy: read.Lossy, Result: result, Text: text, Snapshot: snap}, nil
}

// ReadAt reads retained output from an absolute offset without moving
// the model cursor (dsh readAt).
func (r *LocalJobRegistry) ReadAt(id jobs.JobID, from int64, caller jobs.AgentRef) (jobs.JobOutputRead, error) {
	if from < 0 {
		return jobs.JobOutputRead{}, fmt.Errorf("invalid output read offset: expected a non-negative safe integer, got %d", from)
	}
	t, err := r.lookup(id, caller)
	if err != nil {
		return jobs.JobOutputRead{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ring.readFrom(from), nil
}

// Remove drops one settled job's record (dsh remove).
func (r *LocalJobRegistry) Remove(id jobs.JobID, caller jobs.AgentRef) error {
	t, err := r.lookup(id, caller)
	if err != nil {
		return err
	}
	if snap := t.snapshot(); !isTerminal(snap.Status) {
		return fmt.Errorf("job %s is still %s; kill it and wait for settlement before removing it", id, snap.Status)
	}
	r.drop([]*trackedTask{t})
	return nil
}

// Kill records an intent even if the producer has not returned hooks yet.
func (r *LocalJobRegistry) Kill(id jobs.JobID, caller jobs.AgentRef, reason string) (string, error) {
	var owner string
	if caller != nil {
		owner = caller.ID()
	}
	r.mu.Lock()
	if p := r.pending[id]; p != nil && (p.owner == "" || p.owner == owner) {
		if !p.killed {
			p.killed = true
			p.reason = reason
		}
		r.mu.Unlock()
		return "requested", nil
	}
	t := r.tasks[id]
	r.mu.Unlock()
	if t == nil || (t.ownerSession != "" && t.ownerSession != owner) {
		return "", fmt.Errorf("unknown job %s: %w", id, jobs.ErrJobNotFound)
	}
	return r.stop(t, reason, false), nil
}

// DefaultWaitTimeoutMs is the fallback wait timeout when the caller
// passes nil or opt.TimeoutMs <= 0. Matches dsh's tool-jobs default
// of 30000ms.
const DefaultWaitTimeoutMs int64 = 30000

// Wait blocks until the job settles, the signal cancels, or the
// timeout fires. Always returns the latest snapshot — taken AFTER
// the wait completes so it reflects the settled state. A settlement
// that releases a live wait is reported `awaited`; after settlement the
// terminal projection wins over a racing abort or timeout.
func (r *LocalJobRegistry) Wait(id jobs.JobID, opt *jobs.WaitOption, caller jobs.AgentRef) (jobs.JobSnapshot, error) {
	t, err := r.lookup(id, caller)
	if err != nil {
		return jobs.JobSnapshot{}, err
	}
	// Register as a live waiter before checking settlement.
	t.mu.Lock()
	if isTerminal(t.status) {
		t.mu.Unlock()
		return t.snapshot(), nil
	}
	t.waiters++
	t.mu.Unlock()
	leave := func() {
		t.mu.Lock()
		t.waiters--
		t.mu.Unlock()
	}
	timeoutMs := DefaultWaitTimeoutMs
	var ctx context.Context
	if opt != nil {
		if opt.TimeoutMs > 0 {
			timeoutMs = opt.TimeoutMs
		}
		ctx = opt.Signal
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()
	var waitErr error
	select {
	case <-t.settleCh:
		leave()
		return t.snapshot(), nil
	case <-ctx.Done():
		waitErr = ctx.Err()
	case <-timer.C:
		waitErr = fmt.Errorf("jobs: wait timeout after %dms", timeoutMs)
	}
	leave()
	select {
	case <-t.settleCh:
		return t.snapshot(), nil
	default:
	}
	return t.snapshot(), waitErr
}

// addListener stores a listener under a fresh key and returns its disposer.
func addListener[L any](r *LocalJobRegistry, m map[int]L, l L) func() {
	r.listenerMu.Lock()
	r.nextListener++
	key := r.nextListener
	m[key] = l
	r.listenerMu.Unlock()
	return func() {
		r.listenerMu.Lock()
		delete(m, key)
		r.listenerMu.Unlock()
	}
}

// OnJobDone subscribes a terminal-settlement listener. Returns a
// disposer; callers MUST defer it.
func (r *LocalJobRegistry) OnJobDone(listener jobs.JobDoneListener) func() {
	return addListener(r, r.doneListeners, listener)
}

// OnJobsChanged subscribes a visibility-mutation listener.
func (r *LocalJobRegistry) OnJobsChanged(listener jobs.JobsChangedListener) func() {
	return addListener(r, r.changedListeners, listener)
}

// OnJobOutput subscribes a ring-advance listener.
func (r *LocalJobRegistry) OnJobOutput(listener jobs.JobOutputListener) func() {
	return addListener(r, r.outputListeners, listener)
}

// AttachController marks a controller as present. Subsequent Start
// calls succeed. Duplicate names stay independently disposable.
func (r *LocalJobRegistry) AttachController(name string) func() {
	r.mu.Lock()
	r.controllers[name]++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.controllers[name]--; r.controllers[name] <= 0 {
				delete(r.controllers, name)
			}
			r.mu.Unlock()
		})
	}
}

// Dispose cancels every live job and clears all listeners. Safe to
// call multiple times.
func (r *LocalJobRegistry) Dispose() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	live := make([]*trackedTask, 0, len(r.tasks))
	for _, t := range r.tasks {
		live = append(live, t)
	}
	r.mu.Unlock()
	for _, t := range live {
		r.shutdown(t)
	}
	r.listenerMu.Lock()
	clear(r.doneListeners)
	clear(r.changedListeners)
	clear(r.outputListeners)
	r.listenerMu.Unlock()
}

func (r *LocalJobRegistry) shutdown(t *trackedTask) {
	r.stop(t, "registry disposed", true)
	r.settle(t, jobs.JobOutcome{Status: jobs.JobStatusKilled, Detail: "registry disposed"}, "teardown")
}

// visibleTo mirrors the dsh caller-visibility rule: a snapshot is
// visible iff the caller owns the job (matched by session id) OR the
// job is unowned (no owner supplied to Start).
func visibleTo(snap jobs.JobSnapshot, caller jobs.AgentRef) bool {
	if snap.OwnerSession == "" {
		return true
	}
	if caller == nil {
		return false
	}
	return snap.OwnerSession == caller.ID()
}

func isTerminal(s jobs.JobStatus) bool {
	return s == jobs.JobStatusCompleted || s == jobs.JobStatusKilled || s == jobs.JobStatusFailed
}

// broadcastChanged fires every OnJobsChanged listener. The Go port
// broadcasts to every listener (no scope-chain ordering); consumers
// filter by owner themselves.
func (r *LocalJobRegistry) broadcastChanged(owner jobs.AgentRef) {
	r.listenerMu.Lock()
	ls := make([]jobs.JobsChangedListener, 0, len(r.changedListeners))
	for _, l := range r.changedListeners {
		ls = append(ls, l)
	}
	r.listenerMu.Unlock()
	for _, l := range ls {
		l(owner)
	}
}

// dispatchDone fires every OnJobDone listener.
func (r *LocalJobRegistry) dispatchDone(snap jobs.JobSnapshot, owner jobs.AgentRef) {
	r.listenerMu.Lock()
	ls := make([]jobs.JobDoneListener, 0, len(r.doneListeners))
	for _, l := range r.doneListeners {
		ls = append(ls, l)
	}
	r.listenerMu.Unlock()
	for _, l := range ls {
		l(snap, owner)
	}
}

// broadcastOutput fires every OnJobOutput listener.
func (r *LocalJobRegistry) broadcastOutput(id jobs.JobID, owner string, total int64) {
	r.listenerMu.Lock()
	ls := make([]jobs.JobOutputListener, 0, len(r.outputListeners))
	for _, l := range r.outputListeners {
		ls = append(ls, l)
	}
	r.listenerMu.Unlock()
	for _, l := range ls {
		l(id, owner, total)
	}
}

// Plugin provides LocalJobRegistry as the cordis service `jobs`. The
// agent-registry is OPTIONAL: when present, the registry looks up
// Agent objects by id for OnJobDone listener delivery. When absent,
// the listeners receive an id-only owner reference.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:  LoaderName,
		Apply: apply,
	}
}

func intOf(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

func apply(ctx *cordis.Context, cfg any) error {
	agents, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	var c Config
	if m, ok := cfg.(map[string]any); ok {
		if v, ok := intOf(m["maxConcurrentJobsPerOwner"]); ok {
			c.MaxConcurrentJobsPerOwner = int(v)
		}
		if v, ok := intOf(m["retainBytes"]); ok {
			c.RetainBytes = v
		}
		if v, ok := intOf(m["settledRetainBytes"]); ok {
			c.SettledRetainBytes = v
		}
		if v, ok := intOf(m["pumpPollMs"]); ok {
			c.PumpPollMs = int(v)
		}
	}
	reg := NewLocalRegistry(ctx, agents, c)
	if _, err := ctx.Provide(jobs.ServiceName, reg, nil); err != nil {
		return err
	}
	return nil
}

func init() { loader.Register(LoaderName, Plugin()) }
