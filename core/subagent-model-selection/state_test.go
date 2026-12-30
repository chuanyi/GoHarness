// Behavior tests for the session projection unit and the
// RecordSubagentModelSelection helper. Together with
// session-controller's projection assembly, these pin the wire contract
// for the `subagentModelSelectionPolicy` cell.
package subagentmodelselection_test

import (
	"reflect"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/subagent-model-selection"
)

// TestPolicyProjection_Init_ReturnsNil pins the empty-log cell shape.
func TestPolicyProjection_Init_ReturnsNil(t *testing.T) {
	def := subagentmodelselection.PolicyProjectionDefinition()
	got := def.Init(session.Header{ID: "s1"})
	if got != nil {
		t.Fatalf("Init should return nil; got %#v", got)
	}
}

// TestPolicyProjection_Apply_RecordsFirstEvent verifies the once-only
// fold: the first matching event captures the route list, subsequent
// events are no-ops and preserve the captured reference.
func TestPolicyProjection_Apply_RecordsFirstEvent(t *testing.T) {
	def := subagentmodelselection.PolicyProjectionDefinition()

	ev := session.Event{
		Type: subagentmodelselection.SessionEventType,
		Data: map[string]any{
			"allowedModels": []any{
				map[string]any{"provider": "p1", "model": "m1"},
				map[string]any{"provider": "p2", "model": "m2"},
			},
		},
	}

	state := def.Init(session.Header{})
	state = def.Apply(state, ev)
	got, ok := state.(subagentmodelselection.PolicyState)
	if !ok {
		t.Fatalf("expected PolicyState; got %T", state)
	}
	if !reflect.DeepEqual(got, subagentmodelselection.PolicyState{
		{Provider: "p1", Model: "m1"},
		{Provider: "p2", Model: "m2"},
	}) {
		t.Fatalf("captured policy = %#v", got)
	}

	// Second matching event is a no-op: same reference out (dsh
	// reference-equality gate lets the registry skip view work).
	state2 := def.Apply(state, ev)
	if !reflect.DeepEqual(state, state2) {
		t.Fatalf("duplicate event should leave state unchanged; got %#v", state2)
	}
}

// TestPolicyProjection_Apply_IgnoresOtherEvents pins the unrelated-event
// pass-through: the policy stays nil until a matching event arrives.
func TestPolicyProjection_Apply_IgnoresOtherEvents(t *testing.T) {
	def := subagentmodelselection.PolicyProjectionDefinition()
	state := def.Init(session.Header{})
	for _, typ := range []string{"user/message", "turn/start", "tool/result"} {
		state = def.Apply(state, session.Event{Type: typ, Data: "irrelevant"})
	}
	if state != nil {
		t.Fatalf("expected nil state to persist across irrelevant events; got %#v", state)
	}
}

// TestPolicyProjection_Apply_RejectsMalformedRoutes verifies the dsh
// assertion that the event payload itself carries a valid route list —
// a malformed event panics through the registry's fold-error channel.
func TestPolicyProjection_Apply_RejectsMalformedRoutes(t *testing.T) {
	def := subagentmodelselection.PolicyProjectionDefinition()

	t.Run("empty allowedModels rejected", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("Apply should panic on empty allowedModels")
			}
			msg, _ := r.(error)
			if msg == nil || !strings.Contains(msg.Error(), "at least one route") {
				t.Fatalf("panic = %v; expected 'at least one route'", r)
			}
		}()
		def.Apply(nil, session.Event{
			Type: subagentmodelselection.SessionEventType,
			Data: map[string]any{"allowedModels": []any{}},
		})
	})

	t.Run("missing allowedModels rejected", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Apply should panic on missing allowedModels")
			}
		}()
		def.Apply(nil, session.Event{
			Type: subagentmodelselection.SessionEventType,
			Data: map[string]any{},
		})
	})

	t.Run("non-object entry rejected", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Apply should panic on non-object entry")
			}
		}()
		def.Apply(nil, session.Event{
			Type: subagentmodelselection.SessionEventType,
			Data: map[string]any{"allowedModels": []any{"not-an-object"}},
		})
	})

	t.Run("empty provider rejected", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Apply should panic on empty provider")
			}
		}()
		def.Apply(nil, session.Event{
			Type: subagentmodelselection.SessionEventType,
			Data: map[string]any{"allowedModels": []any{
				map[string]any{"provider": "", "model": "m"},
			}},
		})
	})
}

// TestPolicyProjection_View_DetachesCopy pins the view contract: the
// returned slice is a fresh copy, so consumers may retain without
// watching the fold for later edits.
func TestPolicyProjection_View_DetachesCopy(t *testing.T) {
	def := subagentmodelselection.PolicyProjectionDefinition()
	state := def.Apply(def.Init(session.Header{}), session.Event{
		Type: subagentmodelselection.SessionEventType,
		Data: map[string]any{"allowedModels": []any{
			map[string]any{"provider": "p1", "model": "m1"},
		}},
	})
	view := def.View(state)
	routes, ok := view.([]subagentmodelselection.AllowedModelRoute)
	if !ok {
		t.Fatalf("expected []AllowedModelRoute; got %T", view)
	}
	if !reflect.DeepEqual(routes, []subagentmodelselection.AllowedModelRoute{
		{Provider: "p1", Model: "m1"},
	}) {
		t.Fatalf("view = %#v", routes)
	}

	// Empty state view must be nil (not an empty slice) so the cell
	// remains absent from client-visible projection snapshots.
	emptyView := def.View(def.Init(session.Header{}))
	if emptyView != nil {
		t.Fatalf("empty view should be nil; got %#v", emptyView)
	}
}

// TestRecordSubagentModelSelection_EndToEnd exercises the helper against
// a real session.Store: the recorded event lands in the log, and a
// subsequent fold run captures the policy.
func TestRecordSubagentModelSelection_EndToEnd(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	sess := store.Prepare("sess_record", session.PrepareOptions{})

	routes := []subagentmodelselection.AllowedModelRoute{
		{Provider: "p1", Model: "m1"},
		{Provider: "p2", Model: "m2"},
	}
	if err := subagentmodelselection.RecordSubagentModelSelection(sess, routes); err != nil {
		t.Fatalf("RecordSubagentModelSelection: %v", err)
	}
	events := sess.Events()
	if len(events) != 1 {
		t.Fatalf("expected one log event; got %d", len(events))
	}
	if events[0].Type != subagentmodelselection.SessionEventType {
		t.Fatalf("event type = %q; want %q", events[0].Type, subagentmodelselection.SessionEventType)
	}

	// Now drive the projection unit over the recorded event and verify
	// the captured policy matches.
	def := subagentmodelselection.PolicyProjectionDefinition()
	state := def.Init(sess.Header())
	state = def.Apply(state, events[0])
	got := def.View(state)
	if !reflect.DeepEqual(got, routes) {
		t.Fatalf("projected view = %#v", got)
	}

	// A second RecordSubagentModelSelection is allowed (Append does not
	// dedupe); the projection unit's reference-equality gate suppresses
	// the second record (matches the first).
	if err := subagentmodelselection.RecordSubagentModelSelection(sess, routes); err != nil {
		t.Fatalf("second RecordSubagentModelSelection: %v", err)
	}
	events = sess.Events()
	if len(events) != 2 {
		t.Fatalf("expected two log events; got %d", len(events))
	}
	state2 := def.Apply(state, events[1])
	if !reflect.DeepEqual(state, state2) {
		t.Fatalf("second event should be a no-op; got %#v vs %#v", state, state2)
	}
}

// TestRecordSubagentModelSelection_RejectsInvalidRoutes pins the
// helper's validation: an empty / malformed route list fails before the
// event is appended.
func TestRecordSubagentModelSelection_RejectsInvalidRoutes(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	sess := store.Prepare("sess_invalid", session.PrepareOptions{})

	cases := []struct {
		name    string
		routes  []subagentmodelselection.AllowedModelRoute
		wantErr string
	}{
		{
			name:    "empty slice",
			routes:  nil,
			wantErr: "at least one route",
		},
		{
			name: "duplicate route",
			routes: []subagentmodelselection.AllowedModelRoute{
				{Provider: "p", Model: "m"},
				{Provider: "p", Model: "m"},
			},
			wantErr: "repeats route",
		},
		{
			name: "empty provider",
			routes: []subagentmodelselection.AllowedModelRoute{
				{Provider: "", Model: "m"},
			},
			wantErr: "non-empty provider and model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := subagentmodelselection.RecordSubagentModelSelection(sess, tc.routes)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q should contain %q", err.Error(), tc.wantErr)
			}
			if got := sess.Events(); len(got) != 0 {
				t.Fatalf("failed validation must not append; got %d events", len(got))
			}
		})
	}
}

func TestRecordSubagentModelSelection_NilSession(t *testing.T) {
	if err := subagentmodelselection.RecordSubagentModelSelection(nil, []subagentmodelselection.AllowedModelRoute{
		{Provider: "p", Model: "m"},
	}); err == nil {
		t.Fatal("expected nil-session error")
	}
}
