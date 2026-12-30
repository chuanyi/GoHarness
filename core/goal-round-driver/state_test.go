package goalrounddriver

import (
	"testing"

	"go-harness/core/goal"
	"go-harness/llm/llm"
)

// TestRenderGoalRoundPrompt verifies the model-visible continuation
// block shape: a single text block with the <goal_round> envelope,
// the JSON-quoted objective, and the round/max counters.
func TestRenderGoalRoundPrompt(t *testing.T) {
	view := goal.GoalView{
		Snapshot: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: "g_abc", Revision: 1},
			Objective:     "完成 demo",
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: 8,
		},
		RoundsStarted: 2,
		Activation:    goal.ActivationArmed,
	}
	blocks := renderGoalRoundPrompt(view, 3)
	if len(blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(blocks))
	}
	if blocks[0].Type != llm.BlockText {
		t.Fatalf("block type = %v, want text", blocks[0].Type)
	}
	txt := blocks[0].Text
	for _, want := range []string{"<goal_round>", "</goal_round>", "Round: 3/8", `"完成 demo"`} {
		if !contains(txt, want) {
			t.Errorf("prompt missing %q\nfull: %s", want, txt)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestValidReservation covers the fence gate's every legal/illegal
// branch. The validReservation is the dsh validReservation gate,
// narrowed for Go's struct semantics.
func TestValidReservation(t *testing.T) {
	content := []llm.ContentBlock{{Type: llm.BlockText, Text: "round body"}}
	src := goal.GoalMessageSource{GoalID: "g_abc", Revision: 1, Round: 1}
	makeState := func() (*DriverState, *goal.GoalView) {
		st := &DriverState{
			Attempt: &RoundAttempt{
				RoundIdentity: RoundIdentity{
					GoalID:   "g_abc",
					Revision: 1,
					Round:    1,
				},
				MessageID: "msg_1",
				Content:   content,
				Phase:     PhaseClaimed,
			},
		}
		view := &goal.GoalView{
			Snapshot: goal.GoalSnapshot{
				Ref:           goal.GoalRef{ID: "g_abc", Revision: 1},
				Objective:     "obj",
				Phase:         goal.GoalPhaseActive,
				MaxGoalRounds: 8,
			},
			RoundsStarted: 0,
			Activation:    goal.ActivationArmed,
		}
		return st, view
	}

	t.Run("happy path", func(t *testing.T) {
		st, view := makeState()
		if !validReservation(st, view, content, src) {
			t.Fatalf("valid: happy path rejected")
		}
	})

	t.Run("nil state rejected", func(t *testing.T) {
		_, view := makeState()
		if validReservation(nil, view, content, src) {
			t.Fatalf("nil state must reject")
		}
	})

	t.Run("nil attempt rejected", func(t *testing.T) {
		_, view := makeState()
		st := &DriverState{}
		if validReservation(st, view, content, src) {
			t.Fatalf("nil attempt must reject")
		}
	})

	t.Run("stopping rejected", func(t *testing.T) {
		st, view := makeState()
		st.Stopping = true
		if validReservation(st, view, content, src) {
			t.Fatalf("stopping must reject")
		}
	})

	t.Run("stale attempt rejected", func(t *testing.T) {
		st, view := makeState()
		st.Attempt.Stale = true
		if validReservation(st, view, content, src) {
			t.Fatalf("stale must reject")
		}
	})

	t.Run("canceled attempt rejected", func(t *testing.T) {
		st, view := makeState()
		st.Attempt.Cancelled = true //nolint:misspell
		if validReservation(st, view, content, src) {
			t.Fatalf("canceled must reject")
		}
	})

	t.Run("queued phase rejected (must be claimed)", func(t *testing.T) {
		st, view := makeState()
		st.Attempt.Phase = PhaseQueued
		if validReservation(st, view, content, src) {
			t.Fatalf("queued phase must reject — only claimed admits")
		}
	})

	t.Run("admitted phase rejected (terminal)", func(t *testing.T) {
		st, view := makeState()
		st.Attempt.Phase = PhaseAdmitted
		if validReservation(st, view, content, src) {
			t.Fatalf("admitted phase must reject — terminal")
		}
	})

	t.Run("wrong goal id rejected", func(t *testing.T) {
		st, view := makeState()
		bad := src
		bad.GoalID = "g_other"
		if validReservation(st, view, content, bad) {
			t.Fatalf("wrong goal id must reject")
		}
	})

	t.Run("wrong revision rejected", func(t *testing.T) {
		st, view := makeState()
		bad := src
		bad.Revision = 2
		if validReservation(st, view, content, bad) {
			t.Fatalf("wrong revision must reject")
		}
	})

	t.Run("wrong round rejected", func(t *testing.T) {
		st, view := makeState()
		bad := src
		bad.Round = 2
		if validReservation(st, view, content, bad) {
			t.Fatalf("wrong round must reject")
		}
	})

	t.Run("content mismatch rejected", func(t *testing.T) {
		st, view := makeState()
		bad := []llm.ContentBlock{{Type: llm.BlockText, Text: "different body"}}
		if validReservation(st, view, bad, src) {
			t.Fatalf("content mismatch must reject")
		}
	})

	t.Run("goal not active rejected", func(t *testing.T) {
		st, view := makeState()
		view.Snapshot.Phase = goal.GoalPhasePaused
		if validReservation(st, view, content, src) {
			t.Fatalf("paused goal must reject")
		}
	})

	t.Run("goal disarmed rejected", func(t *testing.T) {
		st, view := makeState()
		view.Activation = goal.ActivationDisarmed
		if validReservation(st, view, content, src) {
			t.Fatalf("disarmed goal must reject")
		}
	})

	t.Run("goal revision mismatch rejected", func(t *testing.T) {
		st, view := makeState()
		view.Snapshot.Ref.Revision = 2
		if validReservation(st, view, content, src) {
			t.Fatalf("revision mismatch must reject")
		}
	})

	t.Run("missed round rejected", func(t *testing.T) {
		st, view := makeState()
		view.RoundsStarted = 5 // attempt round=1, expected = 6
		if validReservation(st, view, content, src) {
			t.Fatalf("missed round must reject (source.round != goal.roundsStarted+1)")
		}
	})
}

// TestIsGoalRoundSource + extractGoalMessageSource cover the
// source-metadata decoder used to attribute a claimed message to one
// of the driver's synthetic continuation rounds.
func TestIsGoalRoundSource(t *testing.T) {
	good := llm.Source{
		Kind: "user",
		Metadata: map[string]any{
			"goalId":   "g_abc",
			"revision": 3,
			"round":    2,
		},
	}
	if !isGoalRoundSource(good) {
		t.Fatalf("good source should be recognized")
	}
	src, ok := extractGoalMessageSource(good)
	if !ok {
		t.Fatalf("extract ok")
	}
	if src.GoalID != "g_abc" || src.Revision != 3 || src.Round != 2 {
		t.Fatalf("decoded = %+v", src)
	}

	// Missing field → reject.
	for _, missing := range []string{"goalId", "revision", "round"} {
		md := map[string]any{
			"goalId":   "g_abc",
			"revision": 3,
			"round":    2,
		}
		delete(md, missing)
		if isGoalRoundSource(llm.Source{Kind: "user", Metadata: md}) {
			t.Errorf("missing %q should reject", missing)
		}
	}

	// Wrong kind → reject.
	if isGoalRoundSource(llm.Source{Kind: "model"}) {
		t.Errorf("model kind must reject")
	}

	// Empty goalId → reject.
	if isGoalRoundSource(llm.Source{
		Kind: "user",
		Metadata: map[string]any{
			"goalId":   "",
			"revision": 1,
			"round":    1,
		},
	}) {
		t.Errorf("empty goalId must reject")
	}

	// Numeric shape via float64 (encoding/json roundtrip path).
	floatShape := llm.Source{
		Kind: "user",
		Metadata: map[string]any{
			"goalId":   "g_abc",
			"revision": float64(3),
			"round":    float64(2),
		},
	}
	if !isGoalRoundSource(floatShape) {
		t.Errorf("float64 numerics should be recognized")
	}
	if src, ok := extractGoalMessageSource(floatShape); !ok || src.Revision != 3 || src.Round != 2 {
		t.Fatalf("float64 decode: ok=%v src=%+v", ok, src)
	}
}

// TestStateMap covers the per-agent state cache's get/drop/reset.
func TestStateMap(t *testing.T) {
	m := NewStateMap()
	st := m.GetOrCreate("s1", nil)
	if st == nil {
		t.Fatal("GetOrCreate returned nil")
	}
	if m.Get("s1") != st {
		t.Fatal("Get by id mismatch")
	}
	// Same id returns same state.
	if m.GetOrCreate("s1", nil) != st {
		t.Fatal("GetOrCreate returned a fresh state")
	}
	// Reset clears attempt fields but keeps the entry.
	st.Attempt = &RoundAttempt{RoundIdentity: RoundIdentity{GoalID: "g_abc"}}
	st.CompetingQueued = true
	st.Reset()
	if st.Attempt != nil || st.CompetingQueued {
		t.Fatalf("reset failed: attempt=%v competing=%v", st.Attempt, st.CompetingQueued)
	}
	// Drop forgets the entry; next GetOrCreate yields a fresh state.
	m.Drop("s1")
	if m.Get("s1") != nil {
		t.Fatal("Drop did not remove the entry")
	}
	st2 := m.GetOrCreate("s1", nil)
	if st2 == st {
		t.Fatal("GetOrCreate after Drop should yield a fresh state")
	}
}

// TestMarkPhaseTransitions covers the attempt lifecycle helpers.
func TestMarkPhaseTransitions(t *testing.T) {
	st := &DriverState{
		Attempt: &RoundAttempt{
			RoundIdentity: RoundIdentity{GoalID: "g_abc", Revision: 1, Round: 1},
			MessageID:     "msg_1",
			Phase:         PhaseQueued,
		},
	}
	if !st.IsLive() {
		t.Fatal("queued attempt should be live")
	}
	st.MarkClaimed("msg_1")
	if st.Attempt.Phase != PhaseClaimed {
		t.Fatalf("MarkClaimed failed: %v", st.Attempt.Phase)
	}
	if !st.IsLive() {
		t.Fatal("claimed attempt should be live")
	}
	st.MarkAdmitted("msg_1")
	if st.Attempt.Phase != PhaseAdmitted {
		t.Fatalf("MarkAdmitted failed: %v", st.Attempt.Phase)
	}
	if st.IsLive() {
		t.Fatal("admitted attempt should be terminal")
	}
	// Stale/canceled also terminate IsLive.
	st.Attempt = &RoundAttempt{RoundIdentity: RoundIdentity{Round: 1}, MessageID: "m"}
	st.MarkStale()
	if st.IsLive() {
		t.Fatal("stale attempt should not be live")
	}
	st.Attempt = &RoundAttempt{RoundIdentity: RoundIdentity{Round: 1}, MessageID: "m2"}
	st.MarkCancelled("m2")
	if st.IsLive() {
		t.Fatal("canceled attempt should not be live")
	}
	// Wrong message id → noop.
	st.Attempt = &RoundAttempt{RoundIdentity: RoundIdentity{Round: 1}, MessageID: "m3"}
	st.MarkClaimed("other")
	if st.Attempt.Phase != PhaseQueued {
		t.Fatalf("MarkClaimed with wrong id must not transition, got phase=%v", st.Attempt.Phase)
	}
	if st.MarkAdmitted("other") {
		t.Fatal("MarkAdmitted with wrong id must not transition")
	}
	st.MarkCancelled("other")
	if st.Attempt.Cancelled { //nolint:misspell
		t.Fatal("MarkCancelled with wrong id must not transition")
	}
}
