package sessioncontroller

// Wire-shape regression for the session.page / session.history rows.
//
// Bug history: normalizeHistoryEvent used to emit only seq/time/type/data,
// dropping surfaceOp (and sourceEventSeqs). The live follow frame kept
// them, so a running session rendered fine — but after a backend restart
// the browser refetched the log through session.page, and its fold
// (isAppendSurfaceEvent, web-frontend/packages/core/session/src/
// surface.ts:51, used by packages/api/session-controller/src/
// history.ts:301) skips every message row without surfaceOp:'append'.
// The restored conversation collapsed to what the live path re-supplied
// — a single trailing assistant message, with the user's own prompt gone.
//
// The invariant this pins: a history row is byte-identical in shape to
// the follow row for the same event.

import (
	"encoding/json"
	"reflect"
	"testing"

	"go-harness/core/session"
)

func TestNormalizeHistoryEvent_KeepsSurfaceOp(t *testing.T) {
	ev := session.Event{
		Seq:       3,
		Time:      1700000000000,
		Type:      "user/message",
		Data:      map[string]any{"message": map[string]any{"content": []any{}}},
		SurfaceOp: session.SurfaceOp{Append: true},
	}
	raw, err := json.Marshal(normalizeHistoryEvent(ev))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["surfaceOp"] != "append" {
		t.Fatalf("surfaceOp = %v, want \"append\" (client history fold drops rows without it)", got["surfaceOp"])
	}
}

func TestNormalizeHistoryEvent_MatchesFollowFrame(t *testing.T) {
	events := []session.Event{
		{Seq: 0, Type: "user/message", Time: 1, Data: map[string]any{"text": "hi"},
			SurfaceOp: session.SurfaceOp{Append: true}},
		{Seq: 1, Type: "turn/start", Time: 2, Data: map[string]any{"turn": json.Number("1")}},
		{Seq: 2, Type: "assistant/message", Time: 3, Data: map[string]any{"message": map[string]any{"content": []any{}}},
			SurfaceOp: session.SurfaceOp{Append: true}},
		{Seq: 3, Type: "assistant/message", Time: 4, Data: map[string]any{"message": map[string]any{"content": []any{}}},
			SurfaceOp:       session.SurfaceOp{Replace: true, Start: 0, End: 2},
			SourceEventSeqs: []int64{0, 2}},
	}
	for _, ev := range events {
		want, err := json.Marshal(serializeEventForFollow(ev))
		if err != nil {
			t.Fatalf("follow marshal seq %d: %v", ev.Seq, err)
		}
		got, err := json.Marshal(normalizeHistoryEvent(ev))
		if err != nil {
			t.Fatalf("history marshal seq %d: %v", ev.Seq, err)
		}
		var a, b map[string]any
		_ = json.Unmarshal(want, &a)
		_ = json.Unmarshal(got, &b)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("seq %d: history row %s != follow row %s", ev.Seq, got, want)
		}
	}
}

// A usage-only assistant message with null content must ship as [] —
// the client maps over content and null.map throws, blanking the page.
func TestNormalizeHistoryEvent_NullContentRepaired(t *testing.T) {
	ev := session.Event{
		Seq:       1,
		Type:      "assistant/message",
		Data:      map[string]any{"message": map[string]any{"content": nil}},
		SurfaceOp: session.SurfaceOp{Append: true},
	}
	raw, err := json.Marshal(normalizeHistoryEvent(ev))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		Data struct {
			Message struct {
				Content []any `json:"content"`
			} `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v (content must be an array, not null): %s", err, raw)
	}
	if got.Data.Message.Content == nil {
		t.Fatalf("content stayed null: %s", raw)
	}
}
