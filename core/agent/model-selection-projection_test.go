// Unit tests for the modelSelection fold unit. The browser's
// ModelDirectory.syncInputs requires faceOf('modelSelection') to return
// a defined snapshot — even `{lastUsed: null, next: null}` — for the
// directory state to leave 'loading' once the catalog is ready. These
// tests pin that contract at the fold level.
package agent

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
)

// foldModelSelection runs every event of sess through the fold unit
// and returns the View result as a map.
func foldModelSelection(t *testing.T, sess *session.Session) map[string]any {
	t.Helper()
	def := ModelSelectionProjectionDefinition()
	state := def.Init(sess.Header())
	for _, ev := range sess.Events() {
		state = def.Apply(state, ev)
	}
	out, ok := def.View(state).(map[string]any)
	if !ok {
		t.Fatalf("modelSelection view is not a map: %T", def.View(state))
	}
	return out
}

func testProjectionSession(t *testing.T) *session.Session {
	t.Helper()
	st := session.NewStore(cordis.New())
	return st.Prepare("msel_"+t.Name(), session.PrepareOptions{})
}

func TestModelSelectionProjection_FreshSessionHasEmptyView(t *testing.T) {
	s := testProjectionSession(t)
	view := foldModelSelection(t, s)
	if view["lastUsed"] != nil {
		t.Fatalf("fresh session must have lastUsed=nil, got %#v", view["lastUsed"])
	}
	if view["next"] != nil {
		t.Fatalf("fresh session must have next=nil, got %#v", view["next"])
	}
}

func TestModelSelectionProjection_RequestHeaderAdoptsAsLastUsed(t *testing.T) {
	s := testProjectionSession(t)
	s.Append("request/header", map[string]any{
		"turn": 1, "step": 0, "reason": "initial",
		"header": map[string]any{
			"config": map[string]any{
				"provider":        "deepseek-official",
				"model":           "deepseek-flash",
				"reasoningEffort": "high",
			},
		},
	})
	view := foldModelSelection(t, s)
	lu, ok := view["lastUsed"].(*SelectionRecord)
	if !ok {
		t.Fatalf("lastUsed type=%T value=%#v", view["lastUsed"], view["lastUsed"])
	}
	if lu.Provider != "deepseek-official" || lu.Model != "deepseek-flash" || lu.ReasoningEffort != "high" {
		t.Fatalf("lastUsed mismatch: %#v", lu)
	}
	if view["next"] == nil {
		t.Fatalf("next should fall through to lastUsed when pending is nil")
	}
}

func TestModelSelectionProjection_ModelSelectionAdoptsAsPending(t *testing.T) {
	s := testProjectionSession(t)
	s.Append("request/header", map[string]any{
		"header": map[string]any{
			"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
		},
	})
	s.Append("model/selection", map[string]any{
		"provider": "deepseek-official", "model": "deepseek-v4-pro",
	})
	view := foldModelSelection(t, s)
	lu, _ := view["lastUsed"].(*SelectionRecord)
	if lu == nil || lu.Model != "deepseek-flash" {
		t.Fatalf("lastUsed should remain V41 Flash, got %#v", lu)
	}
	next, _ := view["next"].(*SelectionRecord)
	if next == nil || next.Model != "deepseek-v4-pro" {
		t.Fatalf("next should be pending (pro), got %#v", next)
	}
}

func TestModelSelectionProjection_ResetClearsPersistedOverride(t *testing.T) {
	s := testProjectionSession(t)
	s.Append("model/selection", map[string]any{"provider": "mock", "model": "mock-vision"})
	if sel := ModelSelectionOverride(s); sel == nil || sel.Model != "mock-vision" {
		t.Fatalf("missing persisted override: %+v", sel)
	}
	s.Append("model/selection", map[string]any{"inheritDefault": true})
	if sel := ModelSelectionOverride(s); sel != nil {
		t.Fatalf("overridden route survived reset: %+v", sel)
	}
	if view := foldModelSelection(t, s); view["override"] != nil {
		t.Fatalf("reset kept the model in the projection: %v", view)
	}
}

func TestModelSelectionProjection_MalformedEventsAreNoOps(t *testing.T) {
	s := testProjectionSession(t)
	// Empty payload, wrong shape, empty provider/model — none of these
	// should poison the fold state.
	s.Append("request/header", map[string]any{"garbage": true})
	s.Append("model/selection", map[string]any{"provider": "", "model": ""})
	s.Append("step/start", nil)
	view := foldModelSelection(t, s)
	if view["lastUsed"] != nil || view["next"] != nil {
		t.Fatalf("malformed events must not adopt a selection: view=%#v", view)
	}
}

func TestModelSelectionProjection_DuplicateSelectionIsStable(t *testing.T) {
	// Two identical model/selection events. The fold must reuse the
	// same SelectionRecord reference on the second so the broadcaster's
	// reference-equality gate suppresses the second projection frame.
	s := testProjectionSession(t)
	s.Append("model/selection", map[string]any{"provider": "mock", "model": "mock-1"})
	s.Append("model/selection", map[string]any{"provider": "mock", "model": "mock-1"})

	def := ModelSelectionProjectionDefinition()
	state := def.Init(s.Header())
	for _, ev := range s.Events() {
		state = def.Apply(state, ev)
	}
	first := state.(modelSelectionState).pending
	for _, ev := range s.Events() {
		state = def.Apply(state, ev)
	}
	second := state.(modelSelectionState).pending
	if first == nil || second == nil {
		t.Fatalf("pending must be set after the first event")
	}
	if first != second {
		t.Fatalf("duplicate selection must reuse the same SelectionRecord reference (broadcast dedup depends on this)")
	}
}
