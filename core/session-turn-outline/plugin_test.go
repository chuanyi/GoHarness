package sessionturnoutline

import (
	"encoding/json"
	"strings"
	"testing"

	"go-harness/core/session"
)

func text(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// TestPreviewMatchesDsh pins preview() to the output of dsh's JS preview
// for the same inputs (UTF-16 lengths, JS whitespace, ellipsis rules).
func TestPreviewMatchesDsh(t *testing.T) {
	cases := []struct {
		content []any
		limit   int
		want    string
	}{
		{[]any{text("  hello\n\n  world  ")}, 50, "hello world"},
		{[]any{text("a"), map[string]any{"type": "image"}, text("b\tc")}, 50, "a b c"},
		{[]any{text(strings.Repeat("x", 48) + " y")}, 50, strings.Repeat("x", 48) + "…"},
		{[]any{text("这是一个很长的中文提示词，用来测试五十个字符的截断行为是否与浏览器一致，再多写一些字符吧。")}, 50,
			"这是一个很长的中文提示词，用来测试五十个字符的截断行为是否与浏览器一致，再多写一些字符吧。"},
		{[]any{text(strings.Repeat("word ", 30))}, 120, strings.TrimSpace(strings.Repeat("word ", 24)) + "…"},
		{[]any{text(strings.Repeat("z", 300))}, 120, strings.Repeat("z", 119) + "…"},
	}
	for i, c := range cases {
		if got := preview(c.content, c.limit); got != c.want {
			t.Errorf("case %d: got %q want %q", i, got, c.want)
		}
	}
}

func fold(events []session.Event) any {
	def := Definition()
	state := def.Init(session.Header{})
	for _, ev := range events {
		state = def.Apply(state, ev)
	}
	return def.View(state)
}

func TestTurnOutlineFold(t *testing.T) {
	user := func(seq int64, kind, s string) session.Event {
		return session.Event{Seq: seq, Type: "user/message", Data: map[string]any{
			"role": "user", "source": map[string]any{"kind": kind}, "content": []any{text(s)}}}
	}
	assistant := func(seq int64, s string) session.Event {
		return session.Event{Seq: seq, Type: "assistant/message", Data: map[string]any{
			"message": map[string]any{"role": "assistant", "content": []any{text(s)}}}}
	}
	events := []session.Event{
		{Seq: 3, Type: "turn/start", Data: map[string]any{"turn": 1}},
		user(4, "subagent", "not human"),
		user(5, "user", "first   prompt"),
		user(6, "user", "steer keeps first"),
		assistant(7, "draft one"),
		assistant(8, ""),
		assistant(9, "final answer"),
		{Seq: 10, Type: "turn/end", Data: map[string]any{"turn": 1}},
		{Seq: 11, Type: "turn/start", Data: map[string]any{"turn": 1}}, // does not advance: ignored
		{Seq: 12, Type: "turn/start", Data: map[string]any{"turn": 2}},
		{Seq: 13, Type: "turn/end", Data: map[string]any{"turn": 2}},
	}
	raw, _ := json.Marshal(fold(events))
	want := `[{"turn":1,"seq":3,"prompt":"first prompt","response":"final answer"},{"turn":2,"seq":12,"prompt":"","response":""}]`
	if string(raw) != want {
		t.Fatalf("outline:\n got %s\nwant %s", raw, want)
	}
	// A persisted checkpoint row decoded from JSON folds on.
	def := Definition()
	var row any
	_ = json.Unmarshal([]byte(`{"turns":[{"turn":1,"seq":3,"prompt":"p","response":""}],"draft":"d"}`), &row)
	st := def.Apply(row, session.Event{Seq: 20, Type: "turn/end", Data: map[string]any{"turn": 1}})
	raw, _ = json.Marshal(def.View(st))
	if string(raw) != `[{"turn":1,"seq":3,"prompt":"p","response":"d"}]` {
		t.Fatalf("from checkpoint row: %s", raw)
	}
}
