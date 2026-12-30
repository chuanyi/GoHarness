package tokenmeter_test

import (
	"encoding/json"
	"testing"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// TestContextPressureFold pins dsh contextPressureProjectionDefinition:
// the window comes from the newest request/context, the numerator from the
// newest usage sample (input + cache read + cache write, no output), and
// projectedTokens adds the surface movement since the sample.
func TestContextPressureFold(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("p1", session.PrepareOptions{})
	view := func() string {
		raw, _ := json.Marshal(reg.Snapshot(sess, []string{"contextPressure"}).Values["contextPressure"])
		return string(raw)
	}
	if got := view(); got != `{}` {
		t.Fatalf("empty log view = %s", got)
	}
	sess.Append("request/context", map[string]any{"provider": "p", "model": "m", "contextWindow": 1000})
	if got := view(); got != `{"contextWindow":1000}` {
		t.Fatalf("after request/context = %s", got)
	}
	// The sample is taken before the assistant message joins the surface.
	sess.Append("assistant/message", map[string]any{
		"turn": 1, "step": 1,
		"message": llm.Message{ID: "a1", Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.NewTextBlock("answer")}},
		"usage":   map[string]any{"inputTokens": 100, "outputTokens": 7, "cacheReadTokens": 20, "cacheWriteTokens": 3},
	})
	v := map[string]int{}
	_ = json.Unmarshal([]byte(view()), &v)
	if v["pressureTokens"] != 123 || v["contextWindow"] != 1000 || v["projectedTokens"] <= 123 {
		t.Fatalf("after usage = %v", v)
	}
	projected := v["projectedTokens"]
	// A later user message moves the projection, not the sample.
	sess.Append("user/message", llm.Message{ID: "u1", Role: llm.RoleUser, Content: []llm.ContentBlock{llm.NewTextBlock("follow-up question text")}})
	v = map[string]int{}
	_ = json.Unmarshal([]byte(view()), &v)
	if v["pressureTokens"] != 123 || v["projectedTokens"] <= projected {
		t.Fatalf("after user message = %v (projected before %d)", v, projected)
	}
	// A stream-embedded usage chunk on an attempt resets the anchor.
	sess.Append("assistant/attempt", map[string]any{"turn": 2, "step": 1, "stream": []any{
		map[string]any{"type": "chunk", "time": 1, "chunk": map[string]any{"type": "usage", "usage": map[string]any{"inputTokens": 400, "outputTokens": 1}}},
	}})
	v = map[string]int{}
	_ = json.Unmarshal([]byte(view()), &v)
	if v["pressureTokens"] != 400 || v["projectedTokens"] != 400 {
		t.Fatalf("after attempt usage = %v", v)
	}
	// A route without an advertised window drops the denominator.
	sess.Append("request/context", map[string]any{"provider": "p", "model": "other"})
	v = map[string]int{}
	_ = json.Unmarshal([]byte(view()), &v)
	if _, has := v["contextWindow"]; has {
		t.Fatalf("window must be dropped: %v", v)
	}
}
