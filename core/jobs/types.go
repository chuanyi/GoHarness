package jobs

import (
	"context"
	"errors"
	"regexp"
	"sync/atomic"
)

// JobID is a typed string of the form `<kind>-<ordinal>` (e.g.
// `subagent-1`, `bash-3`). The shape is enforced by the JobID brand
// constructor; the registry's internal `counters[kind]` increments on
// every successful Start. dsh mirror: `@deepseek-ai/dsh-jobs/brand`.
type JobID string

// jobIDPattern matches `<word>-<digits>`. Word characters allow
// letters, digits, underscore, and hyphen so kinds like `pty-send`
// work; the last hyphen-separated segment must be digits-only
// (the ordinal). The first segment can be any non-empty
// `kind` token; the regex still rejects strings that don't end in
// a digits-only ordinal.
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+-\d+$`)

// JobID constructs a JobID, returning an error when the input does
// not match `<kind>-<ordinal>`. dsh's brand constructor performs no
// validation; the Go port adds the shape check at construction so
// the invariant is enforced once.
func NewJobID(id string) (JobID, error) {
	if !jobIDPattern.MatchString(id) {
		return "", errors.New("jobs: JobID must match <kind>-<ordinal>")
	}
	return JobID(id), nil
}

// JobStatus is the lifecycle state of one job. Transitions:
//
//	running → stopping → (killed | completed | failed)
//
// `stopping` is observable only when an external caller invokes
// Kill; once settled the snapshot carries one of the terminal states.
// dsh mirror: `@deepseek-ai/dsh-jobs/types.JobStatus`.
type JobStatus string

const (
	JobStatusRunning   JobStatus = "running"
	JobStatusStopping  JobStatus = "stopping"
	JobStatusCompleted JobStatus = "completed"
	JobStatusKilled    JobStatus = "killed"
	JobStatusFailed    JobStatus = "failed"
)

// JobKind is the producer kind. The string is part of the JobID prefix
// and of the wire-visible kind field. New kinds can be added without
// changing this seam (the registry treats them as opaque strings).
type JobKind string

const (
	JobKindSubagent JobKind = "subagent"
	JobKindBash     JobKind = "bash"
	JobKindPtySend  JobKind = "pty-send"
)

// JobOutcome is what the producer resolves with when its work ends.
// One of three terminal statuses + optional detail (the dsh
// Provider diagnostic for subagent failures, `exit code: N` for bash)
// + optional Output — the dsh JobOutcome.result: a return value for
// jobs whose result is a value rather than a stream (a subagent's
// report), handed out once by the model's next Read after settlement.
// The output ring carries the stream.
type JobOutcome struct {
	Status JobStatus
	Detail string
	Output string
}

// Output channels (dsh JobChannel). stdout/stderr reach the model's
// consuming read; log is producer narration only observers see.
const (
	ChannelStdout = "stdout"
	ChannelStderr = "stderr"
	ChannelLog    = "log"
)

// JobChunk is one chunk of a job's output ring (dsh JobChunk): absolute
// UTF-8 byte offset, text, channel, and loss marker.
type JobChunk struct {
	At        int64  `json:"at"`
	Text      string `json:"text"`
	Channel   string `json:"channel,omitempty"`
	GapBefore bool   `json:"gapBefore,omitempty"`
}

// SourceRead is one incremental read from a JobOutputSource (dsh
// JobSourceRead).
type SourceRead struct {
	// Text captured since the requested offset (the whole retained tail
	// when lossy).
	Text string
	// Next is the whole-stream offset to resume from.
	Next int64
	// Lossy is true when the requested offset slid out of the source's
	// retained window.
	Lossy bool
	// SpillPath is the host path of a file holding the complete stream,
	// when the source currently keeps one.
	SpillPath string
}

// JobOutputSource is a pull source the registry pumps into the job's
// output ring (dsh JobOutputSource — the subprocess readFrom family).
// The registry owns the cadence and drains every source one last time
// before settlement closes the ring.
type JobOutputSource struct {
	Channel string
	Read    func(from int64) SourceRead
}

// JobOutputRead is the result of one non-consuming ReadAt (dsh
// JobOutputRead).
type JobOutputRead struct {
	// Chunks are the retained chunks overlapping [from, total), in
	// offset order.
	Chunks []JobChunk
	// Next is the offset to resume from — the ring's current total.
	Next int64
	// Lossy is true when `from` fell below the oldest retained byte.
	Lossy bool
}

// ForegroundClaim reserves terminal delivery from Start across gaps between
// Wait calls. Use a fresh zero value per foreground job. The registry settles
// it under the task lock, so a losing caller can immediately Get or Remove.
type ForegroundClaim struct{ state atomic.Uint32 }

const (
	foregroundPending uint32 = iota
	foregroundPromoted
	foregroundAbandoned
	foregroundSettled
)

// Promote transfers future delivery to the background listener. If settlement
// won, the caller still owns the foreground result.
func (c *ForegroundClaim) Promote() bool {
	return c.state.CompareAndSwap(foregroundPending, foregroundPromoted)
}

// Abandon hands cleanup of a late cancellation to the registry, without
// enabling a notice. If settlement won, the caller must remove the record.
func (c *ForegroundClaim) Abandon() bool {
	return c.state.CompareAndSwap(foregroundPending, foregroundAbandoned)
}

// Settle is called once by the registry before publishing terminal status.
func (c *ForegroundClaim) Settle() (reported, remove bool) {
	switch c.state.Swap(foregroundSettled) {
	case foregroundPromoted:
		return false, false
	case foregroundAbandoned:
		return true, true
	default:
		return true, false
	}
}

// JobStart is the producer's contract with the registry: what to run,
// what its hooks are, and who owns the slot.
//
// `Run()` is invoked synchronously by the registry inside Start;
// returning is the registry's signal to allocate the id. The closure
// must therefore be lightweight — heavy work goes on a goroutine
// launched inside Run.
//
// dsh mirror: `@deepseek-ai/dsh-jobs/types.JobStart`.
type JobStart struct {
	// Foreground is nil for independent background jobs.
	Foreground       *ForegroundClaim
	Kind             JobKind
	Label            string
	OutputLimitBytes int64
	Owner            AgentRef
	// Output are pull sources the registry pumps into the ring at its
	// own cadence (dsh JobSpec.output). Optional.
	Output []JobOutputSource
	// Run is the starter (dsh JobSpec.run(handle)): it receives the
	// producer face for the id being issued and returns the hooks.
	Run func(h JobHandle) JobHooks
}

// JobHandle is the producer face handed to JobStart.Run (dsh JobHandle):
// the issued id plus direct writes into the job's output ring and live
// progress line. Writes made inside Run are staged and become visible
// with registration; writes after settlement are dropped.
type JobHandle interface {
	ID() JobID
	// Append adds one chunk to the output ring. Channel is one of
	// ChannelStdout / ChannelStderr / ChannelLog ("" means stdout).
	Append(text, channel string)
	// UpdateProgress replaces the live progress line (cleared at
	// settlement).
	UpdateProgress(line string)
}

// JobHooks is what the producer returns from Run. The registry holds
// `Done` and `Cancel`; `ReadOutput` is optional: a CONSUMING delta
// reader the registry pumps into the output ring like a pull source
// (pty-send). Producers with offset readers use JobStart.Output.
//
// `Done` is closed exactly once with the terminal JobOutcome.
// `Cancel` is invoked at most once by the registry's Kill or
// owner-cleanup path; producers must treat subsequent calls as
// no-ops.
type JobHooks struct {
	Cancel     func(reason string)
	Done       <-chan JobOutcome
	ReadOutput func() string
	// Err rejects the registration: Start returns it and registers
	// nothing (dsh: a throwing starter; its ordinal is skipped).
	Err error
}

// JobSnapshot is the client-visible record for one job (dsh JobView).
// The model-facing tools project it to a public shape; the job/list
// and job/follow streams encode it as a JobView.
type JobSnapshot struct {
	ID               JobID
	Kind             JobKind
	Label            string
	OutputLimitBytes int64
	OwnerSession     string // empty for unowned jobs
	Status           JobStatus
	// Progress is the producer's live progress line; cleared at
	// settlement.
	Progress   string
	Detail     string
	StartedAt  int64 // unix epoch milliseconds
	FinishedAt int64 // 0 while running
	Reported   bool  // terminal delivery claimed (foreground / read / awaited wait)
	// Output ring coordinates (dsh JobView.output): Total is the offset
	// the next chunk starts at; Earliest the oldest retained byte;
	// SpillPaths the complete-stream files the pull sources keep.
	OutputTotal    int64
	OutputEarliest int64
	SpillPaths     []string
	// SettleCause is why the job settled ("producer" | "kill" |
	// "teardown"); empty while live. Awaited reports whether the
	// settlement released a live Wait (dsh settled event `awaited`): the
	// waiting caller already received the terminal state.
	SettleCause string
	Awaited     bool
}

// JobRead is the result of a consuming Read (dsh JobRead): the ring
// chunks since the model cursor, the lossy flag, the producer's result
// once, and the post-read snapshot. Text is the model-facing rendering
// of Chunks (RenderModelDelta) followed by Result, kept for consumers
// that only want one string.
type JobRead struct {
	Chunks   []JobChunk
	Lossy    bool
	Result   string
	Text     string
	Snapshot JobSnapshot
}

// JobDoneListener receives one terminal snapshot per settled job.
// `Owner` is non-nil only when the registry can associate the job
// with an AgentRef; anonymous jobs (no owner supplied to Start)
// pass nil. dsh mirror: `@deepseek-ai/dsh-jobs/types.JobDoneListener`.
type JobDoneListener func(snapshot JobSnapshot, owner AgentRef)

// JobsChangedListener receives one fan-out per registry mutation
// (Start / Settle / Kill / Owner-cleanup). `Owner` is the agent
// whose visibility set changed, or nil for unowned / global changes.
// dsh mirror: `@deepseek-ai/dsh-jobs/types.JobsChangedListener`.
//
// Go adaptation: listeners are stored as a flat slice and invoked
// on every change. dsh's `ScopedLayers<JobLayer>` orders listener
// delivery by owner-scope chain; the Go port omits that ordering
// because every listener filters by owner itself in `list`/`get`/
// `read`. Correctness preserved; in-order delivery not required
// for any current consumer.
type JobsChangedListener func(owner AgentRef)

// JobOutputListener receives one call per ring advance (append or
// settlement) — dsh JobEvent `output`: only the id, the owner session
// and the new total, so an observer schedules a ReadAt from its own
// cursor and the registry never pushes payloads.
type JobOutputListener func(id JobID, ownerSession string, total int64)

// WaitOption tunes Wait behavior. Today only the deadline is
// exposed; future options (poll interval, partial-result streaming)
// can grow here without changing the signature.
type WaitOption struct {
	// TimeoutMs caps the wait. <= 0 means use the registry default.
	TimeoutMs int64
	// Signal cancels the wait on context.Done(). Optional.
	Signal context.Context
}

// ErrJobNotFound is returned by Get / Read / Kill / Wait when no job
// with the given id exists. Callers map this to the wire-level
// "not found" code without leaking the registry implementation.
var ErrJobNotFound = errors.New("jobs: job not found")

// ErrNotImplemented is returned by the abstract placeholder
// (`abstractMarker`) when no concrete JobRegistry implementation is
// mounted. Distinct from ErrJobNotFound so consumers can branch on
// "no registry available" vs "registry available but id missing".
var ErrNotImplemented = errors.New("jobs: no implementation mounted")

// ErrKillTimeout is returned by Kill when the producer's Cancel did
// not transition the job to a terminal state within the kill grace
// window. The registry keeps the job in `stopping`; further Kill
// calls are no-ops until the producer settles.
var ErrKillTimeout = errors.New("jobs: producer did not honor cancel within the kill grace window")
