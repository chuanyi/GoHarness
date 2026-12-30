package subagent

import (
	"testing"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/util/losslessjson"
)

func foldView(t *testing.T, def sessionproj.ProjectionDefinition, h session.Header, events []session.Event) any {
	t.Helper()
	state := def.Init(h)
	for _, ev := range events {
		state = def.Apply(state, ev)
	}
	return def.View(state)
}

func ev(t *testing.T, seq int64, typ string, data any, at int64) session.Event {
	t.Helper()
	raw, err := losslessjson.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	v, err := losslessjson.Unmarshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return session.Event{Seq: seq, Type: typ, Data: v, Time: at}
}

// TestCatalogProjectionListsOwnChildren: direct children appear in catalog
// event order with dsh's row shape; facts inherited through a fork seed are
// not the child's own and are skipped.
func TestCatalogProjectionListsOwnChildren(t *testing.T) {
	events := []session.Event{
		ev(t, 0, SubagentCatalogEventType, catalogEvent{ChildID: "inherited", ChildCreatedAt: 1, Mode: DescriptorModeOneShot}, 1),
		ev(t, 1, SubagentCatalogEventType, map[string]any{"version": 0, "childId": "c1", "childCreatedAt": 5, "mode": "continuable", "label": "cont child"}, 5),
		ev(t, 2, SubagentCatalogEventType, catalogEvent{ChildID: "c2", ChildCreatedAt: 6, Mode: DescriptorModeOneShot}, 6),
	}
	rows, ok := foldView(t, CatalogProjectionDefinition(), session.Header{SeedLength: 1}, events).([]map[string]any)
	if !ok || len(rows) != 2 {
		t.Fatalf("catalog = %#v, want 2 own rows", rows)
	}
	if rows[0]["id"] != "c1" || rows[0]["mode"] != "continuable" || rows[0]["label"] != "cont child" {
		t.Fatalf("row 0 = %#v", rows[0])
	}
	if _, has := rows[1]["label"]; has || rows[1]["mode"] != "one-shot" {
		t.Fatalf("one-shot row without label = %#v", rows[1])
	}
	if empty, _ := foldView(t, CatalogProjectionDefinition(), session.Header{}, nil).([]map[string]any); empty == nil || len(empty) != 0 {
		t.Fatalf("empty catalog view = %#v, want []", empty)
	}
}

// TestIdentityAndTimingProjections: the child view learns its mode from
// its own descriptor (null without one) and accumulates completed turn time.
func TestIdentityAndTimingProjections(t *testing.T) {
	desc := DescriptorData{Version: SubagentDescriptorVersion, Mode: DescriptorModeContinuable, Provider: "spawn", Label: "cont child"}
	events := []session.Event{
		ev(t, 0, "turn/start", map[string]any{"turn": 1}, 1000),
		ev(t, 1, "subagent/descriptor", desc, 1100),
		ev(t, 2, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}, 1600),
	}
	id, ok := foldView(t, IdentityProjectionDefinition(), session.Header{}, events).(map[string]any)
	if !ok || id["mode"] != "continuable" || id["label"] != "cont child" || id["seq"] != int64(1) {
		t.Fatalf("identity = %#v", id)
	}
	if v := foldView(t, IdentityProjectionDefinition(), session.Header{}, events[:1]); v != nil {
		t.Fatalf("identity without descriptor = %#v, want nil (wire null)", v)
	}
	timing, _ := foldView(t, TimingProjectionDefinition(), session.Header{}, events).(map[string]any)
	if timing["settledMs"] != int64(600) || timing["lastTurnCompleted"] != true {
		t.Fatalf("timing = %#v, want settledMs 600 + lastTurnCompleted", timing)
	}
	if _, open := timing["active"]; open {
		t.Fatalf("closed turn still active: %#v", timing)
	}
}
