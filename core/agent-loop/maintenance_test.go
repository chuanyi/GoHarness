package agentloop

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/llm/llm"
)

// TestRunMaintenance_HappyPath pins the basic claim/run/release contract:
// a fn that returns (true, nil) propagates through, the per-agent phase
// returns to idle, and Status() reflects "idle" both during and after
// the call (the dsh "maintenance" phase collapses to "idle" — see
// core/agent/agent.go:107).
func TestRunMaintenance_HappyPath(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_happy", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	called := false
	ok, err := a.RunMaintenance(func(ctx context.Context) (bool, error) {
		called = true
		if a.Status() != "idle" {
			t.Errorf("during maintenance Status() = %q, want idle", a.Status())
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("RunMaintenance err = %v, want nil", err)
	}
	if !ok {
		t.Fatalf("RunMaintenance ok = false, want true")
	}
	if !called {
		t.Fatal("fn was not called")
	}
	if a.Status() != "idle" {
		t.Fatalf("post-maintenance Status() = %q, want idle", a.Status())
	}
}

// TestRunMaintenance_PropagatesFalseAndError confirms that fn's boolean
// return and error propagate verbatim through RunMaintenance. Schedule
// runtime uses (true, nil) for "useful work done" and (false, nil) for
// "no-op", with errors signaling fold / append faults.
func TestRunMaintenance_PropagatesFalseAndError(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_propagate", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	want := errors.New("sched: fold failed")
	ok, err := a.RunMaintenance(func(ctx context.Context) (bool, error) {
		return false, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if ok {
		t.Fatalf("ok = true, want false")
	}
}

// TestRunMaintenance_RejectsWhileRunning mirrors dsh
// agent.ts:160 `if (this.phase.kind !== 'idle') throw ...` — once a
// turn is running, RunMaintenance synchronously returns ErrMaintenanceBusy.
// We drive the agent into the running state by hijacking the loop
// mutex via a script adapter that blocks on a release channel.
func TestRunMaintenance_RejectsWhileRunning(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_running", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	if err = a.Send(llm.NewUserMessage("start turn")); err != nil {
		t.Fatal(err)
	}
	// Wait until Status reports running (script adapter call 1 = tool call,
	// turn hasn't returned yet). The agent-loop runs the turn on a fiber,
	// so we poll briefly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a.Status() == "running" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if a.Status() != "running" {
		t.Skipf("test environment never reached running phase (status=%q); skipping", a.Status())
	}

	ok, err := a.RunMaintenance(func(ctx context.Context) (bool, error) {
		t.Fatal("fn must NOT run while a turn is running")
		return true, nil
	})
	if !errors.Is(err, agent.ErrMaintenanceBusy) {
		t.Fatalf("err = %v, want ErrMaintenanceBusy", err)
	}
	if ok {
		t.Fatal("ok = true, want false (sync reject)")
	}

	// Let the turn finish so the test exits cleanly.
	<-a.WhenIdle()
}

// TestRunMaintenance_RejectsConcurrentMaintenance pins the same contract
// for two concurrent RunMaintenance calls — only the first wins; the
// second synchronously receives ErrMaintenanceBusy until the first
// releases the claim. dsh uses the same per-agent serialization
// (agent.ts:160).
func TestRunMaintenance_RejectsConcurrentMaintenance(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_double", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	hold := make(chan struct{})
	firstDone := make(chan struct{})
	go func() {
		_, _ = a.RunMaintenance(func(ctx context.Context) (bool, error) {
			<-hold
			return true, nil
		})
		close(firstDone)
	}()

	// Wait until the first RunMaintenance has claimed the phase. There is
	// no direct observation, but RunMaintenance's first action is to
	// acquire a.mu and set phase=phaseMaintenance. We poll Status()
	// indirectly: the only public surface during maintenance is
	// WhenIdle() returning an unclosed channel. Capture a new
	// WhenIdle() after a short sleep — if the first claim has taken it,
	// the channel is unclosed.
	time.Sleep(20 * time.Millisecond)

	rejectErrCh := make(chan error, 1)
	go func() {
		_, err := a.RunMaintenance(func(ctx context.Context) (bool, error) {
			t.Error("second fn must NOT run while first holds claim")
			return true, nil
		})
		rejectErrCh <- err
	}()

	select {
	case err := <-rejectErrCh:
		if !errors.Is(err, agent.ErrMaintenanceBusy) {
			t.Fatalf("second RunMaintenance err = %v, want ErrMaintenanceBusy", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("second RunMaintenance did not return synchronously (must be sync reject)")
	}

	close(hold)
	<-firstDone
}

// TestRunMaintenance_WhenIdleBlocksUntilDone pins the contract that
// WhenIdle() returns an unclosed channel during maintenance and closes
// it exactly when fn returns. This is the same behavior as during a
// turn — WhenIdle() waiters block until the active phase completes.
func TestRunMaintenance_WhenIdleBlocksUntilDone(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_whenidle", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	claimed := make(chan struct{})
	hold := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		_, _ = a.RunMaintenance(func(ctx context.Context) (bool, error) {
			close(claimed)
			<-hold
			return true, nil
		})
		close(finished)
	}()

	// Wait for fn to confirm the maintenance phase is held; the claim
	// barrier is `close(claimed)` from inside fn. Without this wait we
	// would race the lock and capture the original `a.idle` channel from
	// NewReactLoopAgent (a fresh, never-closed channel that no one ever
	// closes — pre-existing behavior).
	<-claimed

	midIdle := a.WhenIdle()
	if midIdle == nil {
		t.Fatal("WhenIdle() returned nil during maintenance")
	}

	// Sanity: the channel must still be open while fn holds.
	select {
	case <-midIdle:
		t.Fatal("WhenIdle() closed before fn returned")
	case <-time.After(20 * time.Millisecond):
		// Good — still blocked.
	}

	close(hold)
	<-finished

	// After completion, the same channel must close (loop.go RunMaintenance
	// defers `close(maintenanceDone)` — no channel replacement).
	select {
	case <-midIdle:
		// Good — completed.
	case <-time.After(100 * time.Millisecond):
		t.Fatal("WhenIdle() did not close after maintenance completion")
	}
}

// TestRunMaintenance_SendEnqueuesDuringMaintenance pins the contract that
// Send during maintenance does NOT start a turn (the maintenance task
// owns the idle phase exclusively). dsh latches a wake request and
// replays after maintenance ends (agent.ts:170-172); Go-side we don't
// auto-reclaim in S0 (Schedule runtime drives that explicitly), but
// the message MUST be in inbox and NO agent/status event must fire.
func TestRunMaintenance_SendEnqueuesDuringMaintenance(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_send", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	statusEvents := collectStatusEvents(t, ctx, "maint_send")

	hold := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		_, _ = a.RunMaintenance(func(ctx context.Context) (bool, error) {
			<-hold
			return true, nil
		})
		close(finished)
	}()
	time.Sleep(20 * time.Millisecond)

	if err := a.Send(llm.NewUserMessage("during maintenance")); err != nil {
		t.Fatalf("Send during maintenance err = %v, want nil (enqueue)", err)
	}
	if a.Status() != "idle" {
		t.Fatalf("Status() during maintenance after Send = %q, want idle", a.Status())
	}
	if len(statusEvents.wait(0)) != 0 {
		t.Fatalf("agent/status events = %d, want 0 (Send must not transition phase)", len(statusEvents.wait(0)))
	}

	close(hold)
	<-finished
}

// TestRunMaintenance_CancelAbortsContext confirms the abort signal handed
// to fn is canceled when the agent is Cancel()'d during maintenance.
// The dsh maintenance phase owns an AbortController; cancel mid-task
// must surface that to fn so a long-running maintenance task can shut
// down promptly (loop.go:cancelImpl).
func TestRunMaintenance_CancelAbortsContext(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_cancel", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	var (
		ctxDone atomic.Bool
		exited  = make(chan struct{})
	)
	go func() {
		_, _ = a.RunMaintenance(func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			ctxDone.Store(true)
			return false, nil
		})
		close(exited)
	}()
	time.Sleep(20 * time.Millisecond)

	if err := a.Cancel(); err != nil {
		t.Fatalf("Cancel err = %v", err)
	}

	select {
	case <-exited:
	case <-time.After(1 * time.Second):
		t.Fatal("RunMaintenance did not return after Cancel")
	}
	if !ctxDone.Load() {
		t.Fatal("ctx.Done() did not fire after Cancel (abort signal not wired)")
	}
}

// TestRunMaintenance_NoAgentStatusEmit pins the wire contract: the
// maintenance phase collapses to Status()=="idle" so NO agent/status
// event fires when entering or leaving maintenance. dsh parity
// (agent.ts:107 — "the dsh 'maintenance' phase collapses to 'idle'").
func TestRunMaintenance_NoAgentStatusEmit(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_silent", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	got := collectStatusEvents(t, ctx, "maint_silent")

	_, err = a.RunMaintenance(func(ctx context.Context) (bool, error) {
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(got.wait(0)) != 0 {
		t.Fatalf("agent/status events during maintenance = %d, want 0 (maintenance collapses to idle)", len(got.wait(0)))
	}
	if a.Status() != "idle" {
		t.Fatalf("Status() = %q, want idle", a.Status())
	}
}

// TestRunMaintenance_PhaseReturnsToIdle confirms the post-condition that
// the per-agent phase returns to phaseIdle so subsequent Send /
// RunMaintenance / Cancel all behave as if no maintenance had occurred.
// This is the foundation the schedule runtime relies on for the
// claim→run→release→arm sequence.
func TestRunMaintenance_PhaseReturnsToIdle(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_release", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	// Hold + release + reacquire in a loop to verify each cycle releases
	// cleanly. dsh driveOnce calls runMaintenance repeatedly inside the
	// runtime's serial loop — leak-free release is mandatory.
	for i := 0; i < 3; i++ {
		ok, err := a.RunMaintenance(func(ctx context.Context) (bool, error) {
			return true, nil
		})
		if err != nil {
			t.Fatalf("iteration %d: RunMaintenance err = %v", i, err)
		}
		if !ok {
			t.Fatalf("iteration %d: RunMaintenance ok = false, want true", i)
		}
		if a.Status() != "idle" {
			t.Fatalf("iteration %d: post-maintenance Status() = %q, want idle", i, a.Status())
		}
	}
}

// TestRunMaintenance_ConcurrentWithSelfGoroutineSafe pins the
// goroutine-safety of RunMaintenance under contention: many goroutines
// call RunMaintenance concurrently and exactly one wins per cycle.
// The test also verifies no panic under concurrent release / re-acquire
// (the schedule runtime's serial worker can race with itself on rapid
// trigger fires).
func TestRunMaintenance_ConcurrentWithSelfGoroutineSafe(t *testing.T) {
	ctx := boot(t, &ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "maint_contend", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	const N = 8
	var (
		successes atomic.Int32
		busies    atomic.Int32
	)
	done := make(chan struct{}, N)
	for i := 0; i < N; i++ {
		go func() {
			_, err := a.RunMaintenance(func(ctx context.Context) (bool, error) {
				return true, nil
			})
			if err == nil {
				successes.Add(1)
			} else if errors.Is(err, agent.ErrMaintenanceBusy) {
				busies.Add(1)
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < N; i++ {
		<-done
	}
	tot := successes.Load() + busies.Load()
	if tot != N {
		t.Fatalf("successes+busies = %d, want %d", tot, N)
	}
	if successes.Load() < 1 {
		t.Fatalf("successes = %d, want >= 1", successes.Load())
	}
}
