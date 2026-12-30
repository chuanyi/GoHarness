package jobs_local_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	jobs "go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
)

// ownerAgent is a minimal live agent: the registry's Dispose needs ID,
// Ctx and CancelWithCause.
type ownerAgent struct {
	agent.Agent
	id  string
	ctx *cordis.Context
}

func (a *ownerAgent) ID() string                                   { return a.id }
func (a *ownerAgent) Ctx() *cordis.Context                         { return a.ctx }
func (a *ownerAgent) CancelWithCause(agent.AgentCancelCause) error { return nil }
func (a *ownerAgent) Cancel() error                                { return nil }
func (a *ownerAgent) CancelKeepInbox() error                       { return nil }

// cancellableProducer settles killed when its cancel hook fires.
type cancellableProducer struct {
	mu      sync.Mutex
	reasons []string
	done    chan jobs.JobOutcome
}

func newCancellableProducer() *cancellableProducer {
	return &cancellableProducer{done: make(chan jobs.JobOutcome, 1)}
}

func (p *cancellableProducer) run(jobs.JobHandle) jobs.JobHooks {
	return jobs.JobHooks{
		Done: p.done,
		Cancel: func(reason string) {
			p.mu.Lock()
			p.reasons = append(p.reasons, reason)
			p.mu.Unlock()
			select {
			case p.done <- jobs.JobOutcome{Status: jobs.JobStatusKilled}:
			default:
			}
		},
	}
}

func (p *cancellableProducer) cancelReasons() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.reasons...)
}

func ownerFixture(t *testing.T) (*jobs_local.LocalJobRegistry, *agent.AgentRegistry, *cordis.Context) {
	t.Helper()
	ctx := cordis.New()
	agents := agent.NewRegistry(ctx)
	r := jobs_local.NewLocalRegistry(ctx, agents, jobs_local.Config{})
	t.Cleanup(r.AttachController("test"))
	return r, agents, ctx
}

// TestOwnerDisposalCancelsAndDropsOwnedJobs pins dsh ensureOwnerCleanup /
// disposeOwned: disposing the owning agent cancels its live jobs with
// "owner disposed", settles them as teardown (no completion notice),
// then removes the records. Other owners' jobs are untouched.
func TestOwnerDisposalCancelsAndDropsOwnedJobs(t *testing.T) {
	r, agents, ctx := ownerFixture(t)
	owner := &ownerAgent{id: "child-1", ctx: ctx}
	other := &ownerAgent{id: "root-1", ctx: ctx}
	agents.RegisterForTest(owner.id, owner)
	agents.RegisterForTest(other.id, other)

	var doneMu sync.Mutex
	var settled []jobs.JobSnapshot
	defer r.OnJobDone(func(s jobs.JobSnapshot, _ jobs.AgentRef) {
		doneMu.Lock()
		settled = append(settled, s)
		doneMu.Unlock()
	})()

	owned := newCancellableProducer()
	id, err := r.Start(jobs.JobStart{Kind: jobs.JobKindBash, Label: "owned", Owner: owner, Run: owned.run})
	if err != nil {
		t.Fatal(err)
	}
	survivor := newCancellableProducer()
	otherID, err := r.Start(jobs.JobStart{Kind: jobs.JobKindBash, Label: "other", Owner: other, Run: survivor.run})
	if err != nil {
		t.Fatal(err)
	}

	if err := agents.Dispose(owner.id); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := r.Get(id, owner); errors.Is(err, jobs.ErrJobNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("owned job was not dropped after owner disposal")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := owned.cancelReasons(); len(got) != 1 || got[0] != "owner disposed" {
		t.Fatalf("cancel reasons = %v, want [owner disposed]", got)
	}
	doneMu.Lock()
	if len(settled) != 1 || settled[0].ID != id || settled[0].SettleCause != "teardown" {
		t.Fatalf("settled = %+v, want one teardown settlement of %s", settled, id)
	}
	doneMu.Unlock()
	if snap, err := r.Get(otherID, other); err != nil || snap.Status != jobs.JobStatusRunning {
		t.Fatalf("other owner's job = %+v, %v; want running", snap, err)
	}
	if len(survivor.cancelReasons()) != 0 {
		t.Fatal("other owner's job was canceled")
	}
}

// TestStartRequiresLiveOwner pins dsh resolveOwner: an owned job whose
// owner is not a live agent is refused (nothing would ever clean it up).
func TestStartRequiresLiveOwner(t *testing.T) {
	r, _, _ := ownerFixture(t)
	_, err := r.Start(jobs.JobStart{
		Kind: jobs.JobKindBash, Label: "x", Owner: &fakeAgentRef{id: "gone"},
		Run: newCancellableProducer().run,
	})
	if err == nil || !strings.Contains(err.Error(), `session "gone" has no live agent`) {
		t.Fatalf("err = %v, want no-live-agent refusal", err)
	}
}

// TestProducerHandleAppendAndProgress pins the dsh JobHandle face:
// writes staged inside the starter are visible at registration, live
// appends reach the ring (log channel stays observer-only), progress
// updates the snapshot and clears at settlement, and writes after
// settlement are dropped.
func TestProducerHandleAppendAndProgress(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	defer r.AttachController("test")()

	var handle jobs.JobHandle
	done := make(chan jobs.JobOutcome, 1)
	var changes int
	var mu sync.Mutex
	defer r.OnJobsChanged(func(jobs.AgentRef) { mu.Lock(); changes++; mu.Unlock() })()

	id, err := r.Start(jobs.JobStart{Kind: "workflow", Label: "wf", Run: func(h jobs.JobHandle) jobs.JobHooks {
		handle = h
		h.Append("staged\n", jobs.ChannelLog)
		h.UpdateProgress("phase 0")
		return jobs.JobHooks{Done: done, Cancel: func(string) {}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if handle.ID() != id {
		t.Fatalf("handle id %q != job id %q", handle.ID(), id)
	}
	snap, _ := r.Get(id, nil)
	if snap.Progress != "phase 0" || snap.OutputTotal != int64(len("staged\n")) {
		t.Fatalf("staged writes not visible at registration: %+v", snap)
	}

	mu.Lock()
	before := changes
	mu.Unlock()
	handle.UpdateProgress("phase 1")
	handle.Append("out\n", "")
	mu.Lock()
	after := changes
	mu.Unlock()
	if after != before+1 {
		t.Fatalf("progress update should broadcast one change, got %d", after-before)
	}
	snap, _ = r.Get(id, nil)
	if snap.Progress != "phase 1" {
		t.Fatalf("progress = %q", snap.Progress)
	}
	at, _ := r.ReadAt(id, 0, nil)
	if len(at.Chunks) != 2 || at.Chunks[0].Channel != jobs.ChannelLog || at.Chunks[1].Channel != jobs.ChannelStdout {
		t.Fatalf("ring chunks = %+v", at.Chunks)
	}
	read, _ := r.Read(id, nil)
	if strings.Contains(read.Text, "staged") || !strings.Contains(read.Text, "out") {
		t.Fatalf("model read should skip log narration, got %q", read.Text)
	}

	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	if _, err := r.Wait(id, &jobs.WaitOption{TimeoutMs: 2000}, nil); err != nil {
		t.Fatal(err)
	}
	snap, _ = r.Get(id, nil)
	if snap.Progress != "" {
		t.Fatalf("progress not cleared at settlement: %q", snap.Progress)
	}
	total := snap.OutputTotal
	handle.Append("late\n", "")
	handle.UpdateProgress("late")
	snap, _ = r.Get(id, nil)
	if snap.OutputTotal != total || snap.Progress != "" {
		t.Fatalf("writes after settlement must drop: %+v", snap)
	}
}
