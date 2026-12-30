// Behavior tests for LocalJobRegistry. The unit tests exercise the
// registry's lifecycle directly; the plugin test verifies the
// cordis wiring.
package jobs_local_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	jobs "go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
)

func TestLoaderNamePinned(t *testing.T) {
	if jobs_local.LoaderName != "jobs-local" {
		t.Fatalf("LoaderName drift: %q", jobs_local.LoaderName)
	}
}

// TestStartRequiresController_PinsDshErrorMessage: without a
// controller attached, Start returns the dsh verbatim message. This
// is the gate every caller sees first; the message is part of the
// stable wire surface.
func TestStartRequiresController_PinsDshErrorMessage(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	_, err := r.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "test",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{Done: closedOutcomeChan(jobs.JobOutcome{Status: jobs.JobStatusCompleted})}
		},
	})
	if err == nil {
		t.Fatal("expected error when no controller attached")
	}
	want := "background jobs unavailable: no job controller serves this agent (load @deepseek-ai/dsh-tool-jobs in its composition)"
	if err.Error() != want {
		t.Fatalf("error text drift:\n  got  %q\n  want %q", err.Error(), want)
	}
}

// TestStartAfterAttachController_Succeeds: the gate opens after
// AttachController; the producer's hooks fire and the goroutine
// settles.
func TestStartAfterAttachController_Succeeds(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	dispose := r.AttachController("test-controller")
	defer dispose()

	done := make(chan jobs.JobOutcome, 1)
	cancelCalled := false
	var cancelMu sync.Mutex

	id, err := r.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "ok",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{
				Done: done,
				Cancel: func(reason string) {
					cancelMu.Lock()
					cancelCalled = true
					cancelMu.Unlock()
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if id == "" {
		t.Fatal("expected non-empty job id")
	}
	// Settle via done.
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	// Wait for the settle goroutine.
	snap, err := r.Wait(id, nil, nil)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if snap.Status != jobs.JobStatusCompleted {
		t.Fatalf("status = %q, want completed", snap.Status)
	}
	if snap.FinishedAt == 0 {
		t.Fatal("FinishedAt should be set after settle")
	}
	_ = cancelCalled
}

// TestKillTerminalJobReturnsAlreadyFinished: Kill on a terminal job
// is a no-op; the response is "already-finished" without invoking
// the producer's Cancel.
func TestKillTerminalJobReturnsAlreadyFinished(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	done := make(chan jobs.JobOutcome, 1)
	cancelCalled := false
	var mu sync.Mutex

	id, err := r.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "k",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{
				Done: done,
				Cancel: func(reason string) {
					mu.Lock()
					cancelCalled = true
					mu.Unlock()
				},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	// Wait briefly for settle.
	snap, _ := r.Wait(id, nil, nil)
	if snap.Status != jobs.JobStatusCompleted {
		t.Fatalf("expected settled; got %q", snap.Status)
	}

	outcome, err := r.Kill(id, nil, "test")
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if outcome != "already-finished" {
		t.Fatalf("Kill outcome = %q, want already-finished", outcome)
	}
	mu.Lock()
	if cancelCalled {
		t.Fatal("Cancel must not be called for already-terminal job")
	}
	mu.Unlock()
}

// TestKillLiveJobTransitionsToStopping: Kill on a running job moves
// status to "stopping" and returns "requested".
func TestKillLiveJobTransitionsToStopping(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	done := make(chan jobs.JobOutcome) // unbuffered — producer waits
	var cancelMu sync.Mutex
	cancelCalled := false

	id, err := r.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "live",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{
				Done: done,
				Cancel: func(reason string) {
					cancelMu.Lock()
					cancelCalled = true
					cancelMu.Unlock()
				},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := r.Kill(id, nil, "user-stop")
	if err != nil {
		t.Fatal(err)
	}
	if outcome != "requested" {
		t.Fatalf("Kill outcome = %q, want requested", outcome)
	}
	snap, _ := r.Get(id, nil)
	if snap.Status != jobs.JobStatusStopping {
		t.Fatalf("status after Kill = %q, want stopping", snap.Status)
	}
	cancelMu.Lock()
	if !cancelCalled {
		t.Fatal("Cancel must be called for live job")
	}
	cancelMu.Unlock()

	// Now producer settles (post-cancel).
	close(done)
}

// TestWait_CompletesBeforeTimeout: Wait returns the latest snapshot
// when the job settles before the timeout.
func TestWait_CompletesBeforeTimeout(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	done := make(chan jobs.JobOutcome, 1)
	id, err := r.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "wait",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{Done: done}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	snap, err := r.Wait(id, &jobs.WaitOption{TimeoutMs: 1000}, nil)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if snap.Status != jobs.JobStatusCompleted {
		t.Fatalf("status = %q", snap.Status)
	}
}

// TestWait_TimeoutReturnsSnapshot: Wait returns the snapshot even
// when the timeout fires before settlement.
func TestWait_TimeoutReturnsSnapshot(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	done := make(chan jobs.JobOutcome) // never closed
	id, err := r.Start(jobs.JobStart{
		Kind:  jobs.JobKindSubagent,
		Label: "timeout",
		Run: func(jobs.JobHandle) jobs.JobHooks {
			return jobs.JobHooks{Done: done}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	snap, err := r.Wait(id, &jobs.WaitOption{TimeoutMs: 100}, nil)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("error = %q, want timeout", err.Error())
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("Wait took %v; expected ~100ms", time.Since(start))
	}
	if snap.Status != jobs.JobStatusRunning {
		t.Fatalf("snapshot.status = %q, want running", snap.Status)
	}
}

// TestList_FiltersByOwner: owned jobs are visible only to their
// owner; unowned jobs are visible to everyone.
func TestList_FiltersByOwner(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	ownerA := &fakeAgentRef{id: "agent-A"}
	ownerB := &fakeAgentRef{id: "agent-B"}

	doneA := make(chan jobs.JobOutcome, 1)
	doneB := make(chan jobs.JobOutcome, 1)
	doneU := make(chan jobs.JobOutcome, 1)

	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "a", Owner: ownerA, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: doneA} }}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "b", Owner: ownerB, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: doneB} }}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "u", Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: doneU} }}); err != nil {
		t.Fatal(err)
	}

	// Owner A sees A's job + the unowned job.
	visA := r.List(ownerA)
	if len(visA) != 2 {
		t.Fatalf("owner-A visibility = %d, want 2", len(visA))
	}
	// Owner B sees B's job + the unowned job.
	visB := r.List(ownerB)
	if len(visB) != 2 {
		t.Fatalf("owner-B visibility = %d, want 2", len(visB))
	}
	// Nil caller sees only unowned.
	visNil := r.List(nil)
	if len(visNil) != 1 {
		t.Fatalf("nil-caller visibility = %d, want 1 (unowned only)", len(visNil))
	}
}

// TestPerOwnerConcurrentCap: starting more than the cap-owned jobs
// fails; settling one unblocks the next.
func TestPerOwnerConcurrentCap(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{
		MaxConcurrentJobsPerOwner: 2,
	})
	r.AttachController("c")

	owner := &fakeAgentRef{id: "agent-X"}
	done := func() chan jobs.JobOutcome { return make(chan jobs.JobOutcome, 1) }
	d1, d2, d3 := done(), done(), done()

	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "j1", Owner: owner, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: d1} }}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "j2", Owner: owner, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: d2} }}); err != nil {
		t.Fatal(err)
	}
	// Third should fail.
	_, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "j3", Owner: owner, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: d3} }})
	if err == nil {
		t.Fatal("third Start should fail under per-owner cap")
	}
	if !strings.Contains(err.Error(), "background job limit reached") {
		t.Fatalf("error = %q, want dsh limit message", err.Error())
	}
	// Settle one, then start succeeds.
	d1 <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	// settle goroutine needs a tick.
	time.Sleep(10 * time.Millisecond)
	_, err = r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "j3-retry", Owner: owner, Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: d3} }})
	if err != nil {
		t.Fatalf("retry after settle: %v", err)
	}
}

// TestOnJobDone_DispatchedAfterSettle: a listener registered before
// Start receives exactly one terminal snapshot when the job settles.
func TestOnJobDone_DispatchedAfterSettle(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	got := make(chan jobs.JobSnapshot, 1)
	dispose := r.OnJobDone(func(snap jobs.JobSnapshot, owner jobs.AgentRef) {
		got <- snap
	})
	defer dispose()

	done := make(chan jobs.JobOutcome, 1)
	id, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "x", Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: done} }})
	if err != nil {
		t.Fatal(err)
	}
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted, Detail: "done"}

	select {
	case snap := <-got:
		if snap.ID != id {
			t.Fatalf("listener got id=%q, want %q", snap.ID, id)
		}
		if snap.Status != jobs.JobStatusCompleted {
			t.Fatalf("listener got status=%q, want completed", snap.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("OnJobDone listener never fired")
	}
}

// TestOnJobsChanged_FiresOnStartAndSettle: the visibility-change
// listener fires on Start and again on settle.
func TestOnJobsChanged_FiresOnStartAndSettle(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	events := make(chan struct{}, 4)
	dispose := r.OnJobsChanged(func(_ jobs.AgentRef) {
		events <- struct{}{}
	})
	defer dispose()

	done := make(chan jobs.JobOutcome, 1)
	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "ch", Run: func(jobs.JobHandle) jobs.JobHooks { return jobs.JobHooks{Done: done} }}); err != nil {
		t.Fatal(err)
	}
	// Expect at least the Start notification.
	select {
	case <-events:
	case <-time.After(time.Second):
		t.Fatal("OnJobsChanged didn't fire on Start")
	}
	done <- jobs.JobOutcome{Status: jobs.JobStatusCompleted}
	select {
	case <-events:
	case <-time.After(time.Second):
		t.Fatal("OnJobsChanged didn't fire on settle")
	}
}

// TestDispose_CancelsLiveAndClearsListeners: Dispose cancels all
// live jobs (so their settle goroutines exit) and the disposer
// callbacks are no longer invoked.
func TestDispose_CancelsLiveAndClearsListeners(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")

	cancelCh := make(chan string, 4)
	done := make(chan jobs.JobOutcome) // never closed
	if _, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Label: "x", Run: func(jobs.JobHandle) jobs.JobHooks {
		return jobs.JobHooks{
			Done: done,
			Cancel: func(reason string) {
				cancelCh <- reason
			},
		}
	}}); err != nil {
		t.Fatal(err)
	}

	r.Dispose()
	select {
	case reason := <-cancelCh:
		if reason == "" {
			t.Fatal("cancel called with empty reason")
		}
	case <-time.After(time.Second):
		t.Fatal("Dispose did not invoke Cancel")
	}
	// Snapshot now reflects settle (killed).
	snaps := r.List(nil)
	if len(snaps) != 1 {
		t.Fatalf("len(List) after dispose = %d, want 1", len(snaps))
	}
	if snaps[0].Status != jobs.JobStatusKilled {
		t.Fatalf("status after dispose = %q, want killed", snaps[0].Status)
	}
}

// TestValidateSpec_RejectsEmptyLabel: a Start with an empty Label
// fails before any side effects.
func TestValidateSpec_RejectsEmptyLabel(t *testing.T) {
	r := jobs_local.NewLocalRegistry(nil, nil, jobs_local.Config{})
	r.AttachController("c")
	_, err := r.Start(jobs.JobStart{Kind: jobs.JobKindSubagent, Run: func(jobs.JobHandle) jobs.JobHooks {
		return jobs.JobHooks{Done: make(chan jobs.JobOutcome, 1)}
	}})
	if err == nil {
		t.Fatal("expected error for empty label")
	}
}

// TestPlugin_ProvidesJobsService: cordis wiring end-to-end.
func TestPlugin_ProvidesJobsService(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(jobs_local.Plugin(), nil); err != nil {
		t.Fatalf("Plugin: %v", err)
	}
	v, ok := cordis.GetAs[*jobs_local.LocalJobRegistry](ctx, jobs.ServiceName)
	if !ok {
		t.Fatal("jobs service not provided")
	}
	if v == nil {
		t.Fatal("jobs service is nil")
	}
}

// --- helpers ---

// fakeAgentRef is a minimal AgentRef for tests.
type fakeAgentRef struct{ id string }

func (f *fakeAgentRef) ID() string { return f.id }

// closedOutcomeChan returns a Done channel pre-closed with the given
// outcome (for tests where the producer is trivially "done").
func closedOutcomeChan(o jobs.JobOutcome) <-chan jobs.JobOutcome {
	ch := make(chan jobs.JobOutcome, 1)
	ch <- o
	close(ch)
	return ch
}
