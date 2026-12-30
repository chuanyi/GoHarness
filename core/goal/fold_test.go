package goal

import (
	"reflect"
	"testing"
	"time"

	"go-harness/core/session"
)

// TestValidateSnapshotTransition pins the durable phase state machine.
// Every legal op/transition pair admits; every illegal pair rejects.
func TestValidateSnapshotTransition(t *testing.T) {
	cases := []struct {
		name    string
		prev    GoalPhase
		next    GoalPhase
		op      GoalOperation
		wantErr bool
	}{
		// create establishes a snapshot from nothing — prev is the
		// zero-value invalid phase by convention.
		{"create from nothing", "", GoalPhaseActive, GoalOpCreate, false},
		{"create when prev invalid", "", GoalPhasePaused, GoalOpCreate, false},

		// edit keeps phase — prev == next always.
		{"edit preserves active", GoalPhaseActive, GoalPhaseActive, GoalOpEdit, false},
		{"edit preserves paused", GoalPhasePaused, GoalPhasePaused, GoalOpEdit, false},
		{"edit rejects transition", GoalPhaseActive, GoalPhasePaused, GoalOpEdit, true},

		// pause
		{"pause from active", GoalPhaseActive, GoalPhasePaused, GoalOpPause, false},
		{"pause from paused rejected", GoalPhasePaused, GoalPhasePaused, GoalOpPause, true},
		{"pause to wrong phase rejected", GoalPhaseActive, GoalPhaseActive, GoalOpPause, true},

		// resume
		{"resume from paused", GoalPhasePaused, GoalPhaseActive, GoalOpResume, false},
		{"resume from blocked", GoalPhaseBlocked, GoalPhaseActive, GoalOpResume, false},
		{"resume from active rejected", GoalPhaseActive, GoalPhaseActive, GoalOpResume, true},
		{"resume from complete rejected", GoalPhaseComplete, GoalPhaseActive, GoalOpResume, true},

		// complete
		{"complete from active", GoalPhaseActive, GoalPhaseComplete, GoalOpComplete, false},
		{"complete from paused rejected", GoalPhasePaused, GoalPhaseComplete, GoalOpComplete, true},
		{"complete from blocked rejected", GoalPhaseBlocked, GoalPhaseComplete, GoalOpComplete, true},

		// block
		{"block from active", GoalPhaseActive, GoalPhaseBlocked, GoalOpBlock, false},
		{"block from paused rejected", GoalPhasePaused, GoalPhaseBlocked, GoalOpBlock, true},
		{"block from blocked rejected", GoalPhaseBlocked, GoalPhaseBlocked, GoalOpBlock, true},

		// invalid op
		{"unknown op rejected", GoalPhaseActive, GoalPhaseActive, GoalOperation("unknown"), true},
		{"clear not admitted here", GoalPhaseActive, "", GoalOpClear, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateSnapshotTransition(c.prev, c.next, c.op)
			if (err != nil) != c.wantErr {
				t.Fatalf("validateSnapshotTransition(%q,%q,%q) err=%v, wantErr=%v",
					string(c.prev), string(c.next), string(c.op), err, c.wantErr)
			}
		})
	}
}

// TestApply_HappyPath runs the full lifecycle: create → edit → pause →
// resume → complete. Every step accepts and the projection cell reflects
// the latest snapshot.
func TestApply_HappyPath(t *testing.T) {
	createdAt := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC).UnixMilli()
	id := GoalId("g_lifecycle")

	state := GoalProjectionState{}
	steps := []struct {
		op       GoalOperation
		phase    GoalPhase
		revision int
		updated  int64
	}{
		{GoalOpCreate, GoalPhaseActive, 1, createdAt},
		{GoalOpEdit, GoalPhaseActive, 2, createdAt + 100},
		{GoalOpPause, GoalPhasePaused, 3, createdAt + 200},
		{GoalOpResume, GoalPhaseActive, 4, createdAt + 300},
		{GoalOpComplete, GoalPhaseComplete, 5, createdAt + 400},
	}
	for i, s := range steps {
		meta := &SnapshotChangeMeta{
			Kind:      SessionEventType,
			Version:   SessionEventVersion,
			Operation: s.op,
			Goal: GoalSnapshot{
				Ref:           GoalRef{ID: id, Revision: s.revision},
				Objective:     "完成 demo",
				Phase:         s.phase,
				MaxGoalRounds: 32,
			},
			RoundsStarted: i,
			CreatedAt:     createdAt,
			UpdatedAt:     s.updated,
		}
		next, err := ApplySnapshotChange(state, meta)
		if err != nil {
			t.Fatalf("step %d (%s): %v", i, s.op, err)
		}
		if next.Current == nil || next.Current.Goal.Ref.Revision != s.revision || next.Current.Goal.Phase != s.phase {
			t.Fatalf("step %d state: %+v", i, next.Current)
		}
		if next.Failure != "" {
			t.Fatalf("step %d unexpected failure: %s", i, next.Failure)
		}
		state = next
	}
	// Final state carries the complete snapshot.
	if state.Current.Goal.Phase != GoalPhaseComplete {
		t.Fatalf("final phase = %q, want complete", state.Current.Goal.Phase)
	}
	if state.Current.Goal.Ref.Revision != 5 {
		t.Fatalf("final revision = %d, want 5", state.Current.Goal.Ref.Revision)
	}
	if len(state.SeenGoalIds) != 1 || state.SeenGoalIds[0] != id {
		t.Fatalf("seenGoalIds = %v, want [%s]", state.SeenGoalIds, id)
	}
}

// TestApply_BlockPath covers the block transition (only from active).
func TestApply_BlockPath(t *testing.T) {
	id := GoalId("g_block")
	createdAt := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC).UnixMilli()

	state, err := ApplySnapshotChange(GoalProjectionState{}, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 1}, Objective: "obj", Phase: GoalPhaseActive, MaxGoalRounds: 8,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err = ApplySnapshotChange(state, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpBlock,
		Goal: GoalSnapshot{
			Ref:           GoalRef{ID: id, Revision: 2},
			Objective:     "obj",
			Phase:         GoalPhaseBlocked,
			BlockedReason: &GoalBlockReason{Code: BlockedCodeRoundLimit, Message: "rounds exhausted"},
			MaxGoalRounds: 8,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt + 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Current.Goal.Phase != GoalPhaseBlocked {
		t.Fatalf("phase = %q, want blocked", state.Current.Goal.Phase)
	}
	if state.Current.Goal.BlockedReason == nil || state.Current.Goal.BlockedReason.Code != BlockedCodeRoundLimit {
		t.Fatalf("blockedReason = %+v, want round-limit", state.Current.Goal.BlockedReason)
	}
}

// TestApply_ClearPreservesSeenGoalIds — clear tombstones the current
// snapshot but keeps the id in seenGoalIds, so a future create with the
// same id rejects as id-reuse.
func TestApply_ClearPreservesSeenGoalIds(t *testing.T) {
	id := GoalId("g_reuse")
	createdAt := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC).UnixMilli()

	state, err := ApplySnapshotChange(GoalProjectionState{}, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 1}, Objective: "obj", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err = ApplyClearChange(state, &ClearChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpClear,
		Cleared:   GoalRef{ID: id, Revision: 2},
		ClearedAt: createdAt + 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Current != nil {
		t.Fatalf("clear left Current = %+v, want nil", state.Current)
	}
	if len(state.SeenGoalIds) != 1 || state.SeenGoalIds[0] != id {
		t.Fatalf("seenGoalIds after clear = %v, want [%s]", state.SeenGoalIds, id)
	}
	// Now a new create reusing the same id must reject.
	_, err = ApplySnapshotChange(state, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 3}, Objective: "obj2", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt + 100, UpdatedAt: createdAt + 100,
	})
	if err == nil {
		t.Fatalf("id reuse after clear accepted, want id-reuse error")
	}
	if code := errCode(err); code != GoalErrIdReuse {
		t.Fatalf("reuse error code = %q, want %q", code, GoalErrIdReuse)
	}
}

// TestApply_StaleRevisionRejected — non-create ops require
// revision == prev+1. Mismatched revisions fail closed.
func TestApply_StaleRevisionRejected(t *testing.T) {
	id := GoalId("g_stale")
	createdAt := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC).UnixMilli()

	state, err := ApplySnapshotChange(GoalProjectionState{}, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 1}, Objective: "obj", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Edit with revision 5 (skip) → stale.
	_, err = ApplySnapshotChange(state, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpEdit,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 5}, Objective: "obj", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt + 10,
	})
	if code := errCode(err); code != GoalErrStaleRevision {
		t.Fatalf("stale edit code = %q, want %q", code, GoalErrStaleRevision)
	}
}

// TestApply_TimestampMonotonic rejects updatedAt < createdAt and
// updatedAt regressing from the previous snapshot's updatedAt.
func TestApply_TimestampMonotonic(t *testing.T) {
	id := GoalId("g_time")
	createdAt := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC).UnixMilli()

	_, err := ApplySnapshotChange(GoalProjectionState{}, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 1}, Objective: "obj", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt + 100, UpdatedAt: createdAt,
	})
	if code := errCode(err); code != GoalErrInconsistent {
		t.Fatalf("regressing updatedAt code = %q, want %q", code, GoalErrInconsistent)
	}

	// Regression across events: second edit at updatedAt < first.
	state, err := ApplySnapshotChange(GoalProjectionState{}, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 1}, Objective: "obj", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt + 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ApplySnapshotChange(state, &SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpEdit,
		Goal: GoalSnapshot{
			Ref: GoalRef{ID: id, Revision: 2}, Objective: "obj2", Phase: GoalPhaseActive, MaxGoalRounds: 4,
		},
		CreatedAt: createdAt, UpdatedAt: createdAt + 500,
	})
	if code := errCode(err); code != GoalErrInconsistent {
		t.Fatalf("regressing updatedAt across events code = %q, want %q", code, GoalErrInconsistent)
	}
}

// TestApply_FailureFirstStamps — once the cell has reported a failure,
// subsequent events leave the failure in place. The view surfaces the
// failure verbatim.
func TestApply_FailureFirstStamps(t *testing.T) {
	state := GoalProjectionState{}
	bad := session.Event{
		Type: SessionEventType,
		Data: map[string]any{"kind": "wrong", "version": float64(1)},
	}
	state = Apply(state, bad)
	if state.Failure == "" {
		t.Fatalf("expected failure after bad event, got %+v", state)
	}
	firstMsg := state.Failure
	// A second bad event must not overwrite the first failure.
	state = Apply(state, session.Event{
		Type: SessionEventType,
		Data: map[string]any{"kind": "wrong2", "version": float64(1)},
	})
	if state.Failure != firstMsg {
		t.Fatalf("failure overwritten: first=%q, second=%q", firstMsg, state.Failure)
	}
	// And the view returns the failure payload.
	v := ProjectionDefinition().View(state)
	m, ok := v.(map[string]any)
	if !ok || m["failure"] != firstMsg {
		t.Fatalf("view = %+v, want failure=%q", v, firstMsg)
	}
}

// TestApply_UnrelatedEventNoOp — non-goal events leave the state
// reference untouched so the projection drive skips view work.
func TestApply_UnrelatedEventNoOp(t *testing.T) {
	state := GoalProjectionState{}
	ev := session.Event{Type: "user/message", Data: map[string]any{}}
	got := Apply(state, ev)
	// GoalProjectionState contains a slice (SeenGoalIds); use DeepEqual
	// since `==`/`!=` aren't defined for non-comparable structs.
	if !reflect.DeepEqual(got, state) {
		t.Fatalf("unrelated event mutated state: %+v", got)
	}
}

// TestRuntime_DisarmAll verifies the runtime's session-start hook.
func TestRuntime_DisarmAll(t *testing.T) {
	r := NewRuntime()
	r.Set("s1", ActivationArmed)
	r.Set("s2", ActivationArmed)
	r.Set("s3", ActivationDisarmed)
	r.DisarmAll()
	if r.Get("s1").Activation != ActivationDisarmed {
		t.Fatalf("s1 still armed after DisarmAll")
	}
	if r.Get("s2").Activation != ActivationDisarmed {
		t.Fatalf("s2 still armed after DisarmAll")
	}
	if r.Get("s3").Activation != ActivationDisarmed {
		t.Fatalf("s3 changed by DisarmAll")
	}
	// Drop forgets the entry; the next Get returns a fresh disarmed entry.
	r.Drop("s1")
	if r.Get("s1").Activation != ActivationDisarmed {
		t.Fatalf("Drop did not reset s1")
	}
}

// errCode unwraps a GoalError to its Code, or returns "" if not a GoalError.
func errCode(err error) string {
	if g, ok := err.(*GoalError); ok {
		return g.Code
	}
	return ""
}

// TestApply_RoundMessagesAdvanceRoundsStarted — the driver's round
// message landing in the log advances roundsStarted (dsh applyGoalEvent
// user/message branch); out-of-order or foreign rounds are ignored.
func TestApply_RoundMessagesAdvanceRoundsStarted(t *testing.T) {
	id := GoalId("g_rounds")
	state := Apply(GoalProjectionState{}, session.Event{Type: SessionEventType, Data: EncodeSnapshotChange(&SnapshotChangeMeta{
		Kind: SessionEventType, Version: SessionEventVersion, Operation: GoalOpCreate,
		Goal:      GoalSnapshot{Ref: GoalRef{ID: id, Revision: 1}, Objective: "跑通", Phase: GoalPhaseActive, MaxGoalRounds: 2},
		CreatedAt: 1, UpdatedAt: 1,
	})})
	round := func(goalID string, rev, n any) session.Event {
		return session.Event{Type: "user/message", Data: map[string]any{
			"role":   "user",
			"source": map[string]any{"kind": "user", "metadata": map[string]any{"goalId": goalID, "revision": rev, "round": n}},
		}}
	}
	state = Apply(state, round("g_rounds", 1, 1))
	state = Apply(state, round("g_rounds", 1.0, 3.0)) // skips round 2: ignored
	state = Apply(state, round("g_other", 1, 2))      // another goal: ignored
	if state.Current.RoundsStarted != 1 {
		t.Fatalf("roundsStarted = %d, want 1", state.Current.RoundsStarted)
	}
	state = Apply(state, round("g_rounds", 1.0, 2.0)) // a reloaded (JSON) payload
	state = Apply(state, round("g_rounds", 1, 3))     // past maxGoalRounds: ignored
	if state.Current.RoundsStarted != 2 || state.Failure != "" {
		t.Fatalf("state = %+v", state)
	}
}
