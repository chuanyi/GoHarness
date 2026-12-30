// TestRunWorkerExitsClearsRunsEntry is the regression test for the
// "agent goes silent after one goal round" bug. Before the fix
// (commit db3c54da — fix(goal-round-driver): clean d.runs entry on
// worker exit) the runWorker goroutine leaked its entry in
// d.runs[sessionID] on normal exit. requestDrive's "is a worker
// already running?" check then hit the stale entry and returned
// early, so any subsequent goal/changed (or agent/status idle) trigger
// for the same session never spawned a fresh worker — the driver
// silently stopped delivering followups.
//
// dsh parity: packages/goal/goal-round-driver/src/index.ts:231-240
// attaches a .then(retire) handler to every run that clears
// state.run = undefined, so the next requestDrive starts fresh.
// The Go port dropped this cleanup on the normal-exit path.
//
// Symptom (from the user's report, 2026-09-16):
//
//	/goal count files          → succeeds, runs round 1
//	/goal clear                → succeeds
//	/goal count files 2        → goal created, but session does not
//	                             continue — no Followup enqueued
//	                             because the driver worker cannot be
//	                             respawned after its first retire.
package goalrounddriver

import (
	"testing"
	"time"

	"go-harness/core/goal"
)

// TestRunWorkerExitsClearsRunsEntry is the e2e gate for the runs-map
// leak fix. We don't use the full goal-round-driver plugin here —
// that one also disarms every live agent on load, which would mask
// the bug — but we mount it indirectly: a fresh driver + listeners
// per the same pattern as TestGoalChangedTriggersCheckpoint.
func TestRunWorkerExitsClearsRunsEntry(t *testing.T) {
	ctx, store, projections, registry, _, capture := bootGoalChangedHarness(t)

	// Seed the session with an active+armed goal. By the time
	// EmitGoalChanged fires, session-projection's drive has already
	// updated the cell (cordis On session/event is synchronous), so
	// the driver's currentGoal() returns a view and drive() enqueues
	// the first followup.
	sess, ok := store.Get("sess_goal")
	if !ok {
		t.Fatal("seeded session missing")
	}
	now := goal.NowMillis()
	firstMeta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpCreate,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: "g_runs", Revision: 1},
			Objective:     "exercise the worker exit path",
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: 8,
		},
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(firstMeta))

	runtime := goal.NewRuntime()
	runtime.Set(sess.ID(), goal.ActivationArmed)

	d := NewDriver(ctx, NewStateMap(), runtime, projections, registry, store)
	registerListeners(d, ctx)
	st := d.states.GetOrCreate(sess.ID(), capture)

	// Round 1 — first EmitGoalChanged wakes the worker, drive() reads
	// the active+armed view, and Followup lands in the capture.
	goal.EmitGoalChanged(capture, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: firstMeta.Operation,
		Ref:       firstMeta.Goal.Ref,
		Goal: &goal.GoalView{
			Snapshot:      firstMeta.Goal,
			RoundsStarted: 0,
			CreatedAt:     now,
			UpdatedAt:     now,
			Activation:    goal.ActivationArmed,
		},
	})

	if !waitFor(t, func() bool { return len(capture.followups) >= 1 }, 2) {
		t.Fatalf("round 1: driver never enqueued Followup")
	}
	// The worker exits after the first drive pass because
	// Requested is reset to false on entry. We have to wait for the
	// worker goroutine to fully retire so the runs entry is the
	// stale one we're testing against (without the fix, the runs
	// entry stays as a dead closed channel forever).
	if !waitForWorkerRetire(t, d, sess.ID(), 2) {
		t.Fatalf("worker did not retire after first drive pass")
	}

	// Simulate the real-agent pipeline: the goal-round message was
	// queued into the inbox and then admitted to the session log by
	// the agent loop, which advances the driver's reservation. The
	// production code path is the session/event listener (mirroring
	// dsh packages/goal/goal-round-driver/src/index.ts:319-343); this
	// test does not wire the full loop, so we drop the attempt
	// directly. Without this step the second drive would short-
	// circuit on the stale "queued" attempt — a different bug from
	// the one this test is gating.
	st.Attempt = nil

	// Now simulate the user's second /goal create: append a new
	// goal/change event (model-driven, or user via /goal). The
	// fold accepts it (revision bumps to 2, phase stays active),
	// session-projection drives the cell, then we emit goal/changed
	// to wake the driver again.
	editMeta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpEdit,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: "g_runs", Revision: 2},
			Objective:     "second objective",
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: 8,
		},
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(editMeta))
	// Keep runtime armed so drive() is allowed to enqueue round 2.
	runtime.Set(sess.ID(), goal.ActivationArmed)

	goal.EmitGoalChanged(capture, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: editMeta.Operation,
		Ref:       editMeta.Goal.Ref,
		Goal: &goal.GoalView{
			Snapshot:      editMeta.Goal,
			RoundsStarted: 0,
			CreatedAt:     now,
			UpdatedAt:     now,
			Activation:    goal.ActivationArmed,
		},
	})

	// Without the fix: the runs entry from round 1 is stale;
	// requestDrive returns early; no second Followup.
	// With the fix: the worker cleaned up on retire; this
	// EmitGoalChanged starts a fresh worker that drives the cell
	// and enqueues Followup #2.
	if !waitFor(t, func() bool { return len(capture.followups) >= 2 }, 2) {
		t.Fatalf("round 2: driver never enqueued a second Followup after the first worker retired "+
			"(runs map leaked — requestDrive is hitting a stale entry); followups=%+v", capture.followups)
	}

	// Sanity: the new Followup carries the updated goal id /
	// revision so a model-visible round prompt is unambiguous.
	fu := capture.followups[1]
	if v, _ := fu.Source.Metadata["revision"].(int); v != 2 {
		t.Errorf("round 2 Source.Metadata.revision = %v, want 2", fu.Source.Metadata["revision"])
	}
	if v, _ := fu.Source.Metadata["round"].(int); v != 1 {
		t.Errorf("round 2 Source.Metadata.round = %v, want 1 (roundsStarted is still 0 because the previous round was only queued, not admitted)", fu.Source.Metadata["round"])
	}

	// Suppress unused-var warnings: st is referenced by the listener
	// internals; the test only reads it indirectly through drive's
	// Requested/NeedsCheckpoint side effects.
	_ = st
}

// waitForWorkerRetire polls the driver's runs map for the session
// until the worker entry is gone (defer delete landed) or the
// deadline expires. This bridges the worker goroutine's retirement
// without hardcoding a sleep that would flake on slow CI.
func waitForWorkerRetire(t *testing.T, d *Driver, sessionID string, secs int) bool {
	t.Helper()
	deadline := time.Now().Add(time.Duration(secs) * time.Second)
	for {
		d.runMu.Lock()
		_, stillThere := d.runs[sessionID]
		d.runMu.Unlock()
		if !stillThere {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
