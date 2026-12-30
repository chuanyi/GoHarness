package toolgoal

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go-harness/core/goal"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// TestGoalValue_NullView renders the canonical "no current goal"
// payload that get_goal returns when no goal is current.
func TestGoalValue_NullView(t *testing.T) {
	got := GoalValue(nil)
	buf, _ := json.Marshal(got)
	s := string(buf)
	if !strings.Contains(s, `"goal":null`) {
		t.Fatalf("expected goal:null, got %s", s)
	}
}

// TestGoalValue_ViewWithActivation renders the populated payload.
func TestGoalValue_ViewWithActivation(t *testing.T) {
	view := &goal.GoalView{
		Snapshot: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: goal.GoalId("g_test"), Revision: 2},
			Objective:     "实现 demo",
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: 8,
		},
		RoundsStarted: 1,
		Activation:    goal.ActivationArmed,
	}
	got := GoalValue(view)
	buf, _ := json.Marshal(got)
	s := string(buf)
	for _, want := range []string{
		`"goal":{`,
		`"id":"g_test"`,
		`"revision":2`,
		`"roundsStarted":1`,
		`"maxGoalRounds":8`,
		`"activation":"armed"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in %s", want, s)
		}
	}
}

// TestGoalValue_BlockedPhaseIncludesReason covers the blocked reason
// propagation into the wire payload.
func TestGoalValue_BlockedPhaseIncludesReason(t *testing.T) {
	view := &goal.GoalView{
		Snapshot: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: "g_test", Revision: 3},
			Phase:         goal.GoalPhaseBlocked,
			BlockedReason: &goal.GoalBlockReason{Code: "round-limit", Message: "rounds exhausted"},
			MaxGoalRounds: 4,
		},
		RoundsStarted: 4,
		Activation:    goal.ActivationDisarmed,
	}
	got := GoalValue(view)
	buf, _ := json.Marshal(got)
	s := string(buf)
	for _, want := range []string{
		`"phase":"blocked"`,
		`"blockedReason":{`,
		`"code":"round-limit"`,
		`"message":"rounds exhausted"`,
		`"activation":"disarmed"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in %s", want, s)
		}
	}
}

// TestGuidanceText pins the dsh-translated system-prompt section text.
func TestGuidanceText(t *testing.T) {
	text := GuidanceText(3)
	for _, want := range []string{
		"create_goal",
		"get_goal",
		"update_goal",
		"3",
		"consecutive goal rounds",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in guidance", want)
		}
	}
}

// TestFreshGoalID produces a goalId with the "g_" prefix and a
// hex-encoded body of reasonable length.
func TestFreshGoalID(t *testing.T) {
	id := FreshGoalID()
	if !strings.HasPrefix(id, "g_") {
		t.Fatalf("id %q missing g_ prefix", id)
	}
	if len(id) < 10 {
		t.Fatalf("id %q too short", id)
	}
}

// TestParams_SchemasAreValidJSON exercises the public Params schema
// accessors: each must return a losslessjson.Value that round-trips
// losslessly (the tool runtime pulls `.required` + `.properties` from
// these values to drive LLM-side argument validation).
func TestParams_SchemasAreValidJSON(t *testing.T) {
	cases := []struct {
		name string
		fn   func() losslessjson.Value
		want string // a required key that MUST appear in the schema
	}{
		{"GetGoalParams", GetGoalParams, `"type":"object"`},
		{"CreateGoalParams_required_objective", CreateGoalParams, `"objective"`},
		{"UpdateGoalParams_required_goal_id", UpdateGoalParams, `"goal_id"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := c.fn()
			buf, err := losslessjson.Marshal(v)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			s := string(buf)
			if !strings.Contains(s, c.want) {
				t.Errorf("schema missing %q: %s", c.want, s)
			}
		})
	}
}

// TestCreateGoalParams_ObjectiveIsRequired pins the required-field
// contract: the schema must declare `objective` as required.
func TestCreateGoalParams_ObjectiveIsRequired(t *testing.T) {
	v := CreateGoalParams()
	buf, err := losslessjson.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	s := string(buf)
	if !strings.Contains(s, `"required":["objective"]`) {
		t.Errorf("objective must be required: %s", s)
	}
}

// TestUpdateGoalParams_AllActionsEnumPresent pins the action enum
// values (the LLM picks from this closed set).
func TestUpdateGoalParams_AllActionsEnumPresent(t *testing.T) {
	v := UpdateGoalParams()
	buf, err := losslessjson.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	s := string(buf)
	for _, action := range []string{"edit", "pause", "resume", "complete", "blocked"} {
		if !strings.Contains(s, `"`+action+`"`) {
			t.Errorf("action %q must appear in enum: %s", action, s)
		}
	}
}

// TestRenderGoal_EncodesAsTextBlock exercises the public render
// helper: the value is JSON-encoded into a single llm.ContentBlock of
// type BlockText.
func TestRenderGoal_EncodesAsTextBlock(t *testing.T) {
	blocks, err := RenderGoal(nil, losslessjson.MustUnmarshal([]byte(`{"answer":42}`)))
	if err != nil {
		t.Fatalf("RenderGoal: %v", err)
	}
	if len(blocks) != 1 {
		t.Fatalf("blocks: want 1, got %d", len(blocks))
	}
	if blocks[0].Type != llm.BlockText {
		t.Errorf("block type: want BlockText, got %v", blocks[0].Type)
	}
	if !strings.Contains(blocks[0].Text, `"answer":42`) {
		t.Errorf("rendered text missing answer payload: %q", blocks[0].Text)
	}
}

// TestRenderGoal_StringKeyValue exercises the render with a value
// containing a string field (covers the basic JSON path).
func TestRenderGoal_StringKeyValue(t *testing.T) {
	blocks, err := RenderGoal(nil, losslessjson.MustUnmarshal([]byte(`"hello"`)))
	if err != nil {
		t.Fatalf("RenderGoal: %v", err)
	}
	if len(blocks) != 1 {
		t.Fatalf("blocks: want 1, got %d", len(blocks))
	}
	if !strings.Contains(blocks[0].Text, `"hello"`) {
		t.Errorf("rendered text: %q", blocks[0].Text)
	}
}

// TestFreshGoalID_Format pins the g_<16hex> shape and uniqueness over
// a small batch (random source collision is astronomically unlikely
// at 64 bits but we still want a sanity check).
func TestFreshGoalID_Format(t *testing.T) {
	seen := map[string]struct{}{}
	for i := 0; i < 32; i++ {
		id := FreshGoalID()
		if !strings.HasPrefix(id, "g_") {
			t.Fatalf("id %q missing g_ prefix", id)
		}
		// g_ + 16 hex chars = 18 total.
		if len(id) != 18 {
			t.Errorf("id %q: want length 18 (g_ + 16 hex), got %d", id, len(id))
		}
		if _, dup := seen[id]; dup {
			t.Errorf("collision: id %q already seen", id)
		}
		seen[id] = struct{}{}
	}
}

// TestDescriptions_NonEmpty pins the description constants: get /
// create / update goal descriptions must be non-empty strings (the
// LLM sees them in the tool schema). Pinning here prevents
// accidental whitespace-only edits from breaking the LLM contract.
func TestDescriptions_NonEmpty(t *testing.T) {
	for _, d := range []string{getGoalDescription, createGoalDescription, updateGoalDescription} {
		if strings.TrimSpace(d) == "" {
			t.Errorf("description must not be empty: %q", d)
		}
	}
	// Distinctness — the LLM uses these to discriminate which tool to
	// pick; collapsing two into one is a silent regression.
	if getGoalDescription == createGoalDescription ||
		getGoalDescription == updateGoalDescription ||
		createGoalDescription == updateGoalDescription {
		t.Error("descriptions must be pairwise distinct")
	}
}

// TestDefaultBlockedAfterConsecutiveRounds pins the deployment
// default value (matches dsh config default 3). Changing this is a
// breaking change for downstream model behavior.
func TestDefaultBlockedAfterConsecutiveRounds(t *testing.T) {
	if DefaultBlockedAfterConsecutiveRounds != 3 {
		t.Errorf("default threshold: want 3, got %d", DefaultBlockedAfterConsecutiveRounds)
	}
}

// TestGuidanceText_HonorsThreshold pins the dsh-paraphrased rule that
// guidance text must embed the resolved `blockedAfter` value.
func TestGuidanceText_HonorsThreshold(t *testing.T) {
	for _, n := range []int{1, 2, 3, 5, 10} {
		text := GuidanceText(n)
		want := fmt.Sprintf("at least %d", n)
		if !strings.Contains(text, want) {
			t.Errorf("guidance text for threshold=%d must contain %q", n, want)
		}
	}
}

// TestToInt_LosslessJSONNumberShape pins the json.Number bug: the
// wire layer (losslessjson.Unmarshal) decodes any JSON number as
// json.Number, NOT float64/int/int64. A tool-goal version that
// switched only on int/int64/float64 would silently map every
// LLM-supplied revision to 0 and reject update_goal with
// "invalid goal_id/revision" — exactly the symptom observed when
// the LLM called update_goal with `{"revision": 1}` after a real
// /goal session. The test parses a payload via losslessjson (the
// same decoder the tools runtime uses) and confirms toInt extracts
// the integer correctly.
func TestToInt_LosslessJSONNumberShape(t *testing.T) {
	for _, payload := range []string{
		`{"revision": 1}`,
		`{"revision": 256}`,
		`{"max_goal_rounds": 3}`,
	} {
		raw := losslessjson.MustUnmarshal([]byte(payload))
		rec, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("%s: not an object: %T", payload, raw)
		}
		// The numeric field name varies per payload; pick whichever is present.
		key := "revision"
		if _, present := rec[key]; !present {
			key = "max_goal_rounds"
		}
		got, ok := toInt(rec[key])
		if !ok {
			t.Fatalf("%s: toInt returned !ok (still maps json.Number → 0); got %d", payload, got)
		}
		if got <= 0 {
			t.Fatalf("%s: toInt = %d, want positive", payload, got)
		}
	}
}

// TestToInt_OtherShapes pins the four shapes we expect to see in
// practice (losslessjson default + hand-built values from unit
// tests + a JSON literal path that produces float64).
func TestToInt_OtherShapes(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want int
	}{
		{"json.Number(\"7\")", json.Number("7"), 7},
		{"int", int(11), 11},
		{"int64", int64(13), 13},
		{"integral float64", float64(17), 17},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := toInt(c.v)
			if !ok || got != c.want {
				t.Fatalf("toInt(%v %T) = %d, %v; want %d, true", c.v, c.v, got, ok, c.want)
			}
		})
	}
}
