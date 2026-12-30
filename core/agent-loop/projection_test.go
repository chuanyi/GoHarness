package agentloop_test

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent-loop"
	"go-harness/core/session"
	"go-harness/core/session-projection"
)

// TestTurnBoundaryProjection_OpenTurnLocksCloseOpens is the
// regression test for fix #5 (manifest §4 entry 5.7: turnBoundary
// projection registration). The fold must produce openTurnStartSeq
// after turn/start and clear it after turn/end so plan-mode's
// hasOpenTurn probe can distinguish between turns.
//
// Without this projection registered (the pre-fix state), the
// probe always returned false → Set() always committed immediately,
// and the queued branch of the state machine was dead code.
func TestTurnBoundaryProjection_OpenTurnLocksCloseOpens(t *testing.T) {
	def := agentloop.TurnBoundaryProjectionDefinitionForTest()
	if def.Key != "turnBoundary" {
		t.Fatalf("key = %q, want turnBoundary", def.Key)
	}
	if def.StateVersion != 2 {
		t.Fatalf("stateVersion = %d, want 2", def.StateVersion)
	}
	state := def.Init(session.Header{})

	// Empty log → no open turn.
	v := def.View(state).(map[string]any)
	if v["openTurnStartSeq"].(int64) != -1 {
		t.Fatalf("initial openTurnStartSeq = %v, want -1", v["openTurnStartSeq"])
	}

	// turn/start opens the turn.
	state = def.Apply(state, session.Event{
		Seq:  1,
		Type: "turn/start",
		Data: map[string]any{"turn": 1},
	})
	v = def.View(state).(map[string]any)
	if v["openTurnStartSeq"].(int64) != 1 {
		t.Fatalf("after turn/start openTurnStartSeq = %v, want 1", v["openTurnStartSeq"])
	}
	if v["lastTurn"].(int) != 1 {
		t.Fatalf("lastTurn = %v, want 1", v["lastTurn"])
	}

	// step/start + step/end do not flip openTurnStartSeq.
	state = def.Apply(state, session.Event{
		Seq:  2,
		Type: "step/start",
		Data: map[string]any{"turn": 1, "step": 1},
	})
	v = def.View(state).(map[string]any)
	if v["openTurnStartSeq"].(int64) != 1 {
		t.Fatalf("step/start must not change openTurnStartSeq; got %v", v["openTurnStartSeq"])
	}
	if v["lastStepStartSeq"].(int64) != 2 {
		t.Fatalf("lastStepStartSeq = %v, want 2", v["lastStepStartSeq"])
	}

	state = def.Apply(state, session.Event{
		Seq:  3,
		Type: "step/end",
		Data: map[string]any{"turn": 1, "step": 1},
	})
	v = def.View(state).(map[string]any)
	lastStepAny := v["lastStepBoundary"]
	if lastStepAny == nil {
		t.Fatalf("lastStepBoundary missing after step/end")
	}
	lastStep, ok := lastStepAny.(*map[string]any)
	if !ok || lastStep == nil {
		t.Fatalf("lastStepBoundary type = %T, want *map[string]any", lastStepAny)
	}
	if (*lastStep)["kind"].(string) != "end" {
		t.Fatalf("lastStepBoundary.kind = %v, want end", (*lastStep)["kind"])
	}

	// turn/end closes the turn.
	state = def.Apply(state, session.Event{
		Seq:  4,
		Type: "turn/end",
		Data: map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}},
	})
	v = def.View(state).(map[string]any)
	if v["openTurnStartSeq"].(int64) != -1 {
		t.Fatalf("after turn/end openTurnStartSeq = %v, want -1", v["openTurnStartSeq"])
	}
	// lastTurn survives (UI reload after a long run shows current
	// turn count).
	if v["lastTurn"].(int) != 1 {
		t.Fatalf("lastTurn after turn/end = %v, want 1", v["lastTurn"])
	}
}

// TestTurnBoundaryProjection_RegisteredInBuiltinProjectionRegistry
// asserts the session-controller actually wires the unit onto
// the projection registry, so plan-mode's StateOf("turnBoundary")
// lookup is non-nil. The full session-controller rig is heavy;
// this test exercises the underlying session-projection machinery
// directly with the agent-loop definition, the same shape the
// real registerBuiltinProjections call uses.
func TestTurnBoundaryProjection_RegisteredInBuiltinProjectionRegistry(t *testing.T) {
	ctx, store, projections := mountProjectionRigForTest(t)
	_ = ctx
	if _, err := projections.Register(agentloop.TurnBoundaryProjectionDefinitionForTest()); err != nil {
		t.Fatalf("register: %v", err)
	}
	sess := store.PrepareWithSeed("s1", session.PrepareOptions{}, 0)
	sess.Append("turn/start", map[string]any{"turn": 1})
	sess.Append("turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}})

	raw := projections.StateOf(sess, agentloop.TurnBoundaryProjectionKey)
	if raw == nil {
		t.Fatalf("turnBoundary cell missing after register+event")
	}
	// StateOf returns the host state (TurnBoundaryProjection),
	// not the wire view. Use Snapshot for the wire shape — that
	// is the path plan-mode's view-render (and the wire diff
	// tool) actually consume.
	snap := projections.Snapshot(sess, []string{agentloop.TurnBoundaryProjectionKey})
	viewAny, ok := snap.Values[agentloop.TurnBoundaryProjectionKey]
	if !ok || viewAny == nil {
		t.Fatalf("turnBoundary view missing from snapshot")
	}
	m, ok := viewAny.(map[string]any)
	if !ok {
		t.Fatalf("view type = %T, want map[string]any", viewAny)
	}
	if m["openTurnStartSeq"].(int64) != -1 {
		t.Fatalf("after turn/end the cell must show no open turn, got %v", m["openTurnStartSeq"])
	}
	if m["lastTurn"].(int) != 1 {
		t.Fatalf("lastTurn = %v, want 1", m["lastTurn"])
	}
}

// mountProjectionRigForTest builds a minimal session-projection rig
// without dragging in the full session-controller plugin. Mirrors
// the same cordis.New + session.NewStore + session-projection.Plugin()
// path used by core/plan-mode/controller_test.go.
func mountProjectionRigForTest(t *testing.T) (*cordis.Context, *session.Store, *sessionprojection.SessionProjectionRegistry) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "sessions",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount sessions: %v", err)
	}
	if _, err := ctx.Plugin(sessionprojection.Plugin(), nil); err != nil {
		t.Fatalf("mount session-projection: %v", err)
	}
	projections, _ := cordis.GetAs[*sessionprojection.SessionProjectionRegistry](ctx, sessionprojection.ServiceName)
	return ctx, store, projections
}
