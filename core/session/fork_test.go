package session

import (
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
)

func forkSource(t *testing.T) *Session {
	t.Helper()
	s := NewStore(cordis.New()).Prepare("fork-src", PrepareOptions{})
	s.Append("turn/start", map[string]any{"turn": 1})
	s.Append("step/start", map[string]any{"turn": 1, "step": 1})
	s.Append("user/message", llm.NewUserMessage("one"))
	s.Append("assistant/message", map[string]any{"turn": 1, "step": 1, "message": llm.NewAssistantMessage([]llm.ContentBlock{llm.NewTextBlock("done")}, llm.Source{Kind: llm.SourceModel})})
	s.Append("step/end", map[string]any{"turn": 1, "step": 1})
	s.Append("turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}})
	s.Append("session/title", map[string]any{"title": "t"}) // standalone, inside the default cut
	s.Append("turn/start", map[string]any{"turn": 2})
	s.Append("step/start", map[string]any{"turn": 2, "step": 1})
	s.Append("user/message", llm.NewUserMessage("two"))
	s.Append("assistant/message", map[string]any{"turn": 2, "step": 1, "message": llm.NewAssistantMessage([]llm.ContentBlock{
		{Type: llm.BlockToolCall, CallID: "call-started", CallName: "read", Arguments: "{}"},
		{Type: llm.BlockToolCall, CallID: "call-pending", CallName: "read", Arguments: "{}"},
	}, llm.Source{Kind: llm.SourceModel})})
	s.Append("tool/call", map[string]any{"turn": 2, "step": 1, "callId": "call-started", "name": "read", "arguments": map[string]any{}})
	return s
}

// TestForkBoundaryAndSeed: the default cut is the last turn/end plus the
// standalone events after it; a cut inside an open turn is closed with dsh
// forked closers — an error result per unmatched call of the open step
// (started → TOOL_OUTCOME_UNKNOWN citing its tool/call, never started →
// TOOL_NOT_STARTED), step/end, and turn/end {kind:"forked"} — after the
// session/end-seed marker. A seeded child folds it without panicking.
func TestForkBoundaryAndSeed(t *testing.T) {
	src := forkSource(t)
	events := src.Events()
	b, ok := LatestCompletedPrefixBoundary(events)
	if !ok || b != 6 {
		t.Fatalf("default boundary = %d, %v; want 6 (turn/end + title)", b, ok)
	}
	if seed := BuildForkSeed(events, b); len(seed) != 8 || seed[7].Type != "session/end-seed" {
		t.Fatalf("balanced cut seed = %d events, last %q", len(seed), seed[len(seed)-1].Type)
	}

	open := BuildForkSeed(events, int64(len(events)-1))
	var types []string
	for _, ev := range open[len(events):] {
		types = append(types, ev.Type)
	}
	want := []string{"session/end-seed", "tool/result", "tool/result", "step/end", "turn/end"}
	if len(types) != len(want) {
		t.Fatalf("closers = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("closers = %v, want %v", types, want)
		}
	}
	started := eventMap(open[len(events)+1])
	if started["error"].(map[string]any)["code"] != ToolOutcomeUnknownCode || len(open[len(events)+1].SourceEventSeqs) != 1 {
		t.Fatalf("started call closer = %v", started)
	}
	if eventMap(open[len(events)+2])["error"].(map[string]any)["code"] != ToolNotStartedCode {
		t.Fatalf("pending call closer = %v", eventMap(open[len(events)+2]))
	}
	reason := eventMap(open[len(open)-1])["reason"].(map[string]any)
	if reason["kind"] != "forked" {
		t.Fatalf("turn/end reason = %v", reason)
	}
	child := NewStore(cordis.New()).PrepareWithSeed("fork-child", PrepareOptions{ParentSession: src.ID(), Seed: open}, len(events))
	if n := len(child.Surface()); n == 0 {
		t.Fatal("seeded child has an empty surface")
	}
}

// TestCloseInterruptedTurn: a log whose tail turn never ended (the process
// died mid-tool-call) gets dsh interrupted closers when an agent takes it
// over — so the next request has a result for every tool call — and a
// balanced log is left alone.
func TestCloseInterruptedTurn(t *testing.T) {
	s := forkSource(t)
	before := len(s.Events())
	n, err := s.CloseInterruptedTurn()
	if err != nil || n != 4 {
		t.Fatalf("closers = %d, %v; want 4", n, err)
	}
	evs := s.Events()
	var types []string
	for _, ev := range evs[before:] {
		types = append(types, ev.Type)
	}
	if got := strings.Join(types, ","); got != "tool/result,tool/result,step/end,turn/end" {
		t.Fatalf("closers = %s", got)
	}
	res := eventMap(evs[before])
	msg := res["message"].(map[string]any)
	text := msg["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "interrupted after it was recorded") || res["error"].(map[string]any)["code"] != ToolOutcomeUnknownCode {
		t.Fatalf("started call closer = %v", res)
	}
	if reason := eventMap(evs[len(evs)-1])["reason"].(map[string]any); reason["kind"] != "interrupted" {
		t.Fatalf("turn/end reason = %v", reason)
	}
	// Every tool call on the surface now has its result.
	calls, results := 0, 0
	for _, m := range s.Surface() {
		if m.Role == "tool" {
			results++
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockToolCall {
				calls++
			}
		}
	}
	if calls != 2 || results != 2 {
		t.Fatalf("surface tool calls / results = %d / %d", calls, results)
	}
	if n, err := s.CloseInterruptedTurn(); n != 0 || err != nil {
		t.Fatalf("second close = %d, %v", n, err)
	}
}
