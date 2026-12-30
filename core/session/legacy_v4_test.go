package session

import (
	"encoding/json"
	"reflect"
	"testing"

	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

func mustLossless(t *testing.T, raw string) losslessjson.Value {
	t.Helper()
	v, err := losslessjson.Unmarshal([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A V3 session restored from disk must reach the 0.1.7 client in the V4
// shape: the client reads tool/result message.content / isError directly.
func TestFromLog_UpgradesLegacyToolResultToV4(t *testing.T) {
	legacy := `{"turn":1,"step":1,"error":{"name":"E","code":"c"},"meta":{"k":1},` +
		`"message":{"id":"m3","role":"user","extra":"kept",` +
		`"source":{"kind":"tool","callId":"c1"},` +
		`"content":[{"type":"tool-result","toolCallId":"c1","isError":true,"content":[{"type":"text","text":"boom"}]}]}}`
	events := []Event{
		{Type: "user/message", Data: mustLossless(t, `{"id":"m1","role":"user","content":[{"type":"text","text":"hi"}],"source":{"kind":"user"}}`), SurfaceOp: SurfaceOp{Append: true}},
		{Type: "assistant/message", Data: mustLossless(t, `{"turn":1,"step":1,"message":{"id":"m2","role":"assistant","content":[{"type":"tool-call","callId":"c1","callName":"x","arguments":"{}"}],"source":{"kind":"model"}}}`), SurfaceOp: SurfaceOp{Append: true}},
		{Type: "tool/result", Data: mustLossless(t, legacy), SurfaceOp: SurfaceOp{Append: true}},
	}
	s := FromLog(Header{ID: "s"}, events)

	raw, _ := losslessjson.Marshal(s.Events()[2].Data)
	var data map[string]json.RawMessage
	_ = json.Unmarshal(raw, &data)
	var msg map[string]any
	_ = json.Unmarshal(data["message"], &msg)
	if msg["role"] != "tool" || msg["toolCallId"] != "c1" || msg["isError"] != true || msg["id"] != "m3" || msg["extra"] != "kept" {
		t.Fatalf("upgraded message = %v", msg)
	}
	content, _ := msg["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "boom" {
		t.Fatalf("upgraded content = %v, want the flat inner blocks", msg["content"])
	}
	var errField, meta map[string]any
	_ = json.Unmarshal(data["error"], &errField)
	_ = json.Unmarshal(data["meta"], &meta)
	if errField["name"] != "E" || errField["code"] != "c" || meta["k"] != float64(1) || string(data["turn"]) != "1" {
		t.Fatalf("sibling fields not preserved: %s", raw)
	}

	surface := s.Surface()
	if len(surface) != 3 {
		t.Fatalf("surface len = %d", len(surface))
	}
	if tr := surface[2]; tr.Role != llm.RoleTool || tr.ToolCallID != "c1" || !tr.IsError || tr.Content[0].Text != "boom" {
		t.Fatalf("surface tool result = %+v", tr)
	}

	// Non-tool events and already-V4 results are untouched.
	if got := upgradeLegacyEventV4(events[0]); !reflect.DeepEqual(got.Data, events[0].Data) {
		t.Fatal("user/message event was rewritten")
	}
	v4 := s.Events()[2]
	again := upgradeLegacyEventV4(v4)
	a, _ := losslessjson.Marshal(again.Data)
	if string(a) != string(raw) {
		t.Fatalf("V4 event changed on a second upgrade:\n%s\n%s", raw, a)
	}
}

func TestUpgradeLegacySystemSource(t *testing.T) {
	ev := Event{Type: "system/message", Data: mustLossless(t,
		`{"turn":1,"step":1,"message":{"id":"s1","role":"system","content":[{"type":"text","text":"sys"}],"source":{"kind":"plugin","plugin":"@deepseek-ai/dsh-system-prompt"}}}`)}
	raw, _ := losslessjson.Marshal(upgradeLegacyEventV4(ev).Data)
	var data struct {
		Message struct {
			Source map[string]any `json:"source"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &data)
	if len(data.Message.Source) != 1 || data.Message.Source["kind"] != "system-prompt" {
		t.Fatalf("source = %v, want {kind: system-prompt}", data.Message.Source)
	}
}
