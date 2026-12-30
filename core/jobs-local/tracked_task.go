package jobs_local

import (
	"sync"
	"time"

	"go-harness/core/jobs"
)

// trackedTask is the registry's mutable record for one in-flight or
// settled job. dsh mirror: `LocalJobRegistry.TrackedJob`.
type trackedTask struct {
	id               jobs.JobID
	kind             jobs.JobKind
	label            string
	outputLimitBytes int64
	ownerSession     string // empty for unowned jobs

	mu              sync.Mutex
	status          jobs.JobStatus
	progress        string
	detail          string
	result          string
	resultDelivered bool
	startedAt       int64
	finishedAt      int64
	reported        bool
	killReason      string
	settleCause     string
	awaited         bool
	waiters         int
	foreground      *jobs.ForegroundClaim
	ring            outputRing
	modelCursor     int64
	spillPaths      []string
	// registered is set once Start commits the record; producer writes
	// staged before it are announced by registration itself.
	registered bool

	cancel func(reason string)
	done   <-chan jobs.JobOutcome
	// sources are the pull sources the pump drains (JobStart.Output plus
	// the legacy consuming ReadOutput hook).
	sources []jobs.JobOutputSource

	// settledOnce guards the settle transition so two concurrent
	// events (e.g. producer settles then registry disposes) collapse to
	// one settlement.
	settledOnce sync.Once
	// settleCh is closed by settle() and read by Wait() so concurrent
	// waiters unblock.
	settleCh chan struct{}
}

func newTrackedTask(id jobs.JobID, spec jobs.JobStart, owner string) *trackedTask {
	t := &trackedTask{
		id:               id,
		foreground:       spec.Foreground,
		kind:             spec.Kind,
		label:            spec.Label,
		outputLimitBytes: spec.OutputLimitBytes,
		status:           jobs.JobStatusRunning,
		startedAt:        time.Now().UnixMilli(),
		settleCh:         make(chan struct{}),
	}
	if spec.Owner != nil {
		t.ownerSession = owner
	}
	t.sources = append(t.sources, spec.Output...)
	return t
}

// bindHooks records the starter's hooks and pull sources (the commit
// point of registration).
func (t *trackedTask) bindHooks(hooks jobs.JobHooks) {
	t.cancel = hooks.Cancel
	t.done = hooks.Done
	if hooks.ReadOutput != nil {
		// The legacy hook is a consuming delta reader: every call returns
		// the text produced since the previous one, so the pump's offset
		// is just the running byte count.
		read := hooks.ReadOutput
		t.sources = append(t.sources, jobs.JobOutputSource{Read: func(from int64) jobs.SourceRead {
			text := read()
			return jobs.SourceRead{Text: text, Next: from + int64(len(text))}
		}})
	}
	t.spillPaths = make([]string, len(t.sources))
}

// snapshotLocked projects a detached copy of the task; caller holds t.mu.
func (t *trackedTask) snapshotLocked() jobs.JobSnapshot {
	var spills []string
	seen := map[string]bool{}
	for _, p := range t.spillPaths {
		if p != "" && !seen[p] {
			seen[p] = true
			spills = append(spills, p)
		}
	}
	return jobs.JobSnapshot{
		ID:               t.id,
		Kind:             t.kind,
		Label:            t.label,
		OutputLimitBytes: t.outputLimitBytes,
		OwnerSession:     t.ownerSession,
		Status:           t.status,
		Progress:         t.progress,
		Detail:           t.detail,
		StartedAt:        t.startedAt,
		FinishedAt:       t.finishedAt,
		Reported:         t.reported,
		OutputTotal:      t.ring.total,
		OutputEarliest:   t.ring.earliest,
		SpillPaths:       spills,
		SettleCause:      t.settleCause,
		Awaited:          t.awaited,
	}
}

// snapshot returns a detached copy of the task's current state.
func (t *trackedTask) snapshot() jobs.JobSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}
