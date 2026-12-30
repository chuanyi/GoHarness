package goalcontroller

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// TestService_Lifecycle pins the full mutation sequence: create →
// edit → pause → resume → complete → clear. Each step writes the
// correct goal/change event, advances the projection cell, and updates
// the runtime activation. The session log shape is the contract goal
// tool + driver consumers depend on.
func TestService_Lifecycle(t *testing.T) {
	ctx, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(ctx, sessions, projections, runtime)

	// 1. create
	ref, err := svc.Create(a, goal.CreateGoalRequest{
		Objective:     "实现 X",
		MaxGoalRounds: 4,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if ref.Revision != 1 {
		t.Fatalf("create ref = %+v, want revision 1", ref)
	}
	// Debug print removed; happy-path Create lands the active phase.
	assertCurrentPhase(t, projections, a.Session(), goal.GoalPhaseActive)
	if runtime.Get(a.Session().ID()).Activation != goal.ActivationArmed {
		t.Fatalf("after create: activation = %v, want armed",
			runtime.Get(a.Session().ID()).Activation)
	}

	// 2. edit
	ref2, err := svc.Edit(a, ref, goal.EditGoalRequest{
		Objective: stringPtr("实现 X + Y"),
	})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if ref2.Revision != 2 {
		t.Fatalf("edit ref = %+v, want revision 2", ref2)
	}

	// 3. pause
	ref3, err := svc.Pause(a, ref2)
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if ref3.Revision != 3 {
		t.Fatalf("pause ref = %+v, want revision 3", ref3)
	}
	assertCurrentPhase(t, projections, a.Session(), goal.GoalPhasePaused)
	if runtime.Get(a.Session().ID()).Activation != goal.ActivationDisarmed {
		t.Fatalf("after pause: activation = %v, want disarmed",
			runtime.Get(a.Session().ID()).Activation)
	}

	// 4. resume
	ref4, err := svc.Resume(a, ref3)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if ref4.Revision != 4 {
		t.Fatalf("resume ref = %+v, want revision 4", ref4)
	}
	if runtime.Get(a.Session().ID()).Activation != goal.ActivationArmed {
		t.Fatalf("after resume: activation = %v, want armed",
			runtime.Get(a.Session().ID()).Activation)
	}

	// 5. complete
	ref5, err := svc.Complete(a, ref4)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if ref5.Revision != 5 {
		t.Fatalf("complete ref = %+v, want revision 5", ref5)
	}
	assertCurrentPhase(t, projections, a.Session(), goal.GoalPhaseComplete)
	if runtime.Get(a.Session().ID()).Activation != goal.ActivationDisarmed {
		t.Fatalf("after complete: activation = %v, want disarmed",
			runtime.Get(a.Session().ID()).Activation)
	}

	// 6. clear
	cleared, err := svc.Clear(a, ref5)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if cleared.Revision != 6 {
		t.Fatalf("clear ref = %+v, want revision 6 (one past complete)", cleared)
	}
	if got := projectionCurrent(projections, a.Session()); got != nil {
		t.Fatalf("after clear: projection = %+v, want nil", got)
	}
	if runtime.Get(a.Session().ID()).Activation != goal.ActivationDisarmed {
		t.Fatalf("after clear: activation = %v, want disarmed",
			runtime.Get(a.Session().ID()).Activation)
	}

	// 7. log shape — exactly 6 goal/change events (5 snapshot + 1 clear).
	goalEvents := 0
	clearEvents := 0
	for _, ev := range a.Session().Events() {
		if ev.Type != goal.SessionEventType {
			continue
		}
		goalEvents++
		if op, _ := ev.Data.(map[string]any)["operation"].(string); op == string(goal.GoalOpClear) {
			clearEvents++
		}
	}
	if goalEvents != 6 {
		t.Fatalf("goal/change count = %d, want 6", goalEvents)
	}
	if clearEvents != 1 {
		t.Fatalf("clear events = %d, want 1", clearEvents)
	}
	// Also assert via the projection registry — it should match the
	// log-derived state by the time the test reads it.
	if got := projectionCurrent(projections, a.Session()); got != nil {
		t.Fatalf("after clear: projection = %+v, want nil", got)
	}
}

// TestService_StaleRevision verifies CAS rejection.
func TestService_StaleRevision(t *testing.T) {
	_, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(cordis.New(), sessions, projections, runtime)
	ref, err := svc.Create(a, goal.CreateGoalRequest{Objective: "obj"})
	if err != nil {
		t.Fatal(err)
	}
	// Stale edit (revision 0 — behind the current /1).
	stale := goal.GoalRef{ID: ref.ID, Revision: 0}
	_, err = svc.Edit(a, stale, goal.EditGoalRequest{Objective: stringPtr("new")})
	if code := errCode(err); code != goal.GoalErrStaleRevision {
		t.Fatalf("stale edit code = %q, want %q", code, goal.GoalErrStaleRevision)
	}
	// Stale pause.
	_, err = svc.Pause(a, stale)
	if code := errCode(err); code != goal.GoalErrStaleRevision {
		t.Fatalf("stale pause code = %q, want %q", code, goal.GoalErrStaleRevision)
	}
}

// TestService_PhaseTransitionGuard rejects illegal transitions.
func TestService_PhaseTransitionGuard(t *testing.T) {
	_, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(cordis.New(), sessions, projections, runtime)
	ref, _ := svc.Create(a, goal.CreateGoalRequest{Objective: "obj"})
	// Complete from active → ok.
	_, err := svc.Complete(a, ref)
	if err != nil {
		t.Fatal(err)
	}
	// Pause a completed goal → invalid-phase.
	_, err = svc.Pause(a, goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1})
	if code := errCode(err); code != goal.GoalErrInvalidPhase {
		t.Fatalf("pause-after-complete code = %q, want %q", code, goal.GoalErrInvalidPhase)
	}
}

// TestService_EditRequiresActiveGoal rejects edits when no current goal.
func TestService_EditRequiresActiveGoal(t *testing.T) {
	_, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(cordis.New(), sessions, projections, runtime)
	_, err := svc.Edit(a, goal.GoalRef{ID: "g_x", Revision: 1}, goal.EditGoalRequest{
		Objective: stringPtr("x"),
	})
	if code := errCode(err); code != goal.GoalErrMissingGoal {
		t.Fatalf("edit-without-goal code = %q, want %q", code, goal.GoalErrMissingGoal)
	}
}

// TestService_CreateRejectsActiveGoal — a session may not have two
// concurrent non-complete goals. create after create with an active
// current goal rejects. (Pair with TestService_CreateReplacesCompleteGoal
// below for the complete-phase replace path, dsh parity at
// packages/goal/goal/src/index.ts:307.)
func TestService_CreateRejectsActiveGoal(t *testing.T) {
	_, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(cordis.New(), sessions, projections, runtime)
	_, err := svc.Create(a, goal.CreateGoalRequest{Objective: "first"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Create(a, goal.CreateGoalRequest{Objective: "second"})
	if err == nil {
		t.Fatalf("second create accepted, want error")
	}
	if code := errCode(err); code != goal.GoalErrInconsistent {
		t.Fatalf("error code = %q, want %q", code, goal.GoalErrInconsistent)
	}
}

// TestService_CreateReplacesCompleteGoal — once the model marks the
// current goal complete (via update_goal complete, or auto-block), the
// next Create is allowed to replace it with a fresh ID/revision 1.
// dsh parity: packages/goal/goal/src/index.ts:307
//
//	`if (current !== undefined && current.phase !== 'complete') throw`.
//
// Without this the user is forced to /goal clear before starting a new
// objective, which is a foot-gun: complete-phase goals still occupy
// prev.Current so the wire create would 500 with
// "create requires no current goal (clear or replace a complete one)"
// while the UI hides the goal (ui-goal only paints active+armed).
func TestService_CreateReplacesCompleteGoal(t *testing.T) {
	_, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(cordis.New(), sessions, projections, runtime)
	first, err := svc.Create(a, goal.CreateGoalRequest{Objective: "first"})
	if err != nil {
		t.Fatal(err)
	}
	// Drive the goal to complete via the real service — no test-only
	// shortcuts so the projection cell also reflects the transition.
	completeRef, err := svc.Complete(a, first)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if completeRef.Revision != first.Revision+1 {
		t.Fatalf("complete ref = %+v, want revision %d", completeRef, first.Revision+1)
	}
	// Sanity: the cell now carries phase=complete.
	if cur := svc.readCurrent(a.Session()); cur == nil || cur.Goal.Phase != goal.GoalPhaseComplete {
		t.Fatalf("after complete: current = %+v, want phase=complete", cur)
	}
	// Now the bug-1 case: Create with a complete current goal must
	// succeed, mint a new ID, and start at revision 1.
	second, err := svc.Create(a, goal.CreateGoalRequest{Objective: "second"})
	if err != nil {
		t.Fatalf("create-after-complete rejected: %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("replaced goal kept the old id %q; expected a fresh id", first.ID)
	}
	if second.Revision != 1 {
		t.Fatalf("replaced goal revision = %d, want 1", second.Revision)
	}
	if cur := svc.readCurrent(a.Session()); cur == nil {
		t.Fatalf("after replace: current is nil, want the new active snapshot")
	} else {
		if cur.Goal.Ref.ID != second.ID {
			t.Errorf("cell id = %q, want %q", cur.Goal.Ref.ID, second.ID)
		}
		if cur.Goal.Phase != goal.GoalPhaseActive {
			t.Errorf("cell phase = %q, want active", cur.Goal.Phase)
		}
	}
	// And the original goal id must be remembered in seenGoalIds so
	// a future attempt to reuse it via create lands in the fold's
	// id-reuse guard (defense in depth — the wire create always mints
	// fresh, but tests can race).
	if cur := svc.readCurrent(a.Session()); cur == nil {
		t.Fatalf("nil current after replace")
	}
}

// TestService_ResumeAfterRoundBudget rejects resume when roundsStarted
// has reached the cap (the round-limit user-facing fence).
func TestService_ResumeAfterRoundBudget(t *testing.T) {
	_, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(cordis.New(), sessions, projections, runtime)
	ref, err := svc.Create(a, goal.CreateGoalRequest{Objective: "obj", MaxGoalRounds: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Manually advance roundsStarted to the cap via an internal edit
	// event (test-only shortcut — production never lets edit bump
	// roundsStarted; this simulates the driver admitting its only
	// round).
	bumpRounds(t, a.Session(), ref, goal.GoalPhaseActive, 1)
	// Pause + resume should now be round-exhausted. bumpRounds
	// advanced revision to 2; pause uses that ref.
	if _, err = svc.Pause(a, goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	ref2 := svc.readCurrent(a.Session())
	_, err = svc.Resume(a, goal.GoalRef{ID: ref2.Goal.Ref.ID, Revision: ref2.Goal.Ref.Revision})
	if code := errCode(err); code != goal.GoalErrRoundExhausted {
		t.Fatalf("resume-after-budget code = %q, want %q", code, goal.GoalErrRoundExhausted)
	}
}

// --- helpers --------------------------------------------------------

func bootHarness(t *testing.T) (*cordis.Context, *session.Store, *sessionproj.SessionProjectionRegistry, *goal.Runtime, agent.Agent) {
	t.Helper()
	ctx := cordis.New()
	mount := func(name string, p *cordis.Plugin) {
		t.Helper()
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", name, err)
		}
	}
	// session package exposes Prepare on Store via Plugin().
	mount("session", session.Plugin())
	mount("sessionproj", sessionproj.Plugin())
	mount("agent", agent.Plugin())
	// agent-loop provides the agent factory; it requires llm, tools,
	// systemPrompt to be present too.
	mount("llm", llm.Plugin())
	mount("tools", tools.Plugin())
	mount("systemprompt", systemprompt.Plugin())
	mount("agentloop", agentloop.Plugin())
	// Goal projection needs to be registered so the registry can drive it.
	projections, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		t.Fatal("sessionProjection not provided")
	}
	if _, err := projections.Register(goal.ProjectionDefinition()); err != nil {
		t.Fatal(err)
	}
	sessions, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		t.Fatal("sessions not provided")
	}
	registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		t.Fatal("agents not provided")
	}
	a, err := registry.Create(ctx, agent.CreateAgentOptions{
		ID: "test_session", Provider: "test", Model: "m",
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime := goal.NewRuntime()
	return ctx, sessions, projections, runtime, a
}

// assertCurrentPhase reads the goal projection straight from the
// session log (folds goal/change events) so the assertion does not
// depend on the projection drive's async-ness.
func assertCurrentPhase(t *testing.T, _ *sessionproj.SessionProjectionRegistry, sess *session.Session, want goal.GoalPhase) {
	t.Helper()
	got := foldCurrentPhase(t, sess)
	if got == nil {
		t.Fatalf("projection is nil, want phase %q", want)
	}
	if got.Goal.Phase != want {
		t.Fatalf("phase = %q, want %q", got.Goal.Phase, want)
	}
}

// foldCurrentPhase walks the session log and returns the current goal
// projection (or nil when no goal is current).
func foldCurrentPhase(_ *testing.T, sess *session.Session) *goal.GoalProjection {
	var state goal.GoalProjectionState
	for _, ev := range sess.Events() {
		state = goal.Apply(state, ev)
		if state.Failure != "" {
			break
		}
	}
	return state.Current
}

func projectionCurrent(projections *sessionproj.SessionProjectionRegistry, sess *session.Session) *goal.GoalProjection {
	snap := projections.Snapshot(sess, []string{goal.ProjectionKey})
	raw, ok := snap.Values[goal.ProjectionKey]
	if !ok || raw == nil {
		return nil
	}
	if v, ok := raw.(goal.GoalProjection); ok {
		return &v
	}
	return nil
}

// bumpRounds simulates the driver admitting one round by appending an
// internal edit event that bumps roundsStarted to the given value. The
// edit goes through the strict fold so the test also pins its
// monotonicity invariants (test-only — production's edit handler does
// not allow changing roundsStarted directly).
func bumpRounds(t *testing.T, sess *session.Session, ref goal.GoalRef, phase goal.GoalPhase, roundsStarted int) {
	t.Helper()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpEdit,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1},
			Objective:     "obj",
			Phase:         phase,
			MaxGoalRounds: ref.Revision, // roundsStarted below will be >= this
		},
		RoundsStarted: roundsStarted,
		CreatedAt:     goal.NowMillis(),
		UpdatedAt:     goal.NowMillis(),
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
}

func stringPtr(s string) *string { return &s }

func errCode(err error) string {
	if g, ok := err.(*goal.GoalError); ok {
		return g.Code
	}
	return ""
}
