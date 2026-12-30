package client

import (
	"encoding/json"
	"testing"
)

func ev(seq int64, typ string, data any) Event {
	raw, _ := json.Marshal(data)
	return Event{Seq: seq, Time: 1000 * seq, Type: typ, Data: raw}
}

func chunk(seq int64, turn, step int, c map[string]any) Event {
	return ev(seq, "assistant/chunk", map[string]any{"turn": turn, "step": step, "chunk": c})
}

func kinds(c *Conversation) []ItemKind {
	out := make([]ItemKind, len(c.Items))
	for i, it := range c.Items {
		out[i] = it.Kind
	}
	return out
}

func TestConversationStreamsThenSettles(t *testing.T) {
	c := NewConversation("s1")
	c.Apply(ev(1, "user/message", map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi"}}, "source": map[string]any{"kind": "user"}}))
	c.Apply(ev(2, "turn/start", map[string]any{"turn": 1}))
	if !c.Running || c.TurnStarted != 2000 {
		t.Fatalf("turn/start not folded: running=%v started=%d", c.Running, c.TurnStarted)
	}
	c.Apply(chunk(3, 1, 1, map[string]any{"type": "block-start", "index": 0, "blockType": "reasoning"}))
	c.Apply(chunk(4, 1, 1, map[string]any{"type": "reasoning-delta", "index": 0, "text": "thinking "}))
	c.Apply(chunk(5, 1, 1, map[string]any{"type": "block-start", "index": 1, "blockType": "text"}))
	c.Apply(chunk(6, 1, 1, map[string]any{"type": "text-delta", "index": 1, "text": "Hel"}))
	c.Apply(chunk(7, 1, 1, map[string]any{"type": "text-delta", "index": 1, "text": "lo"}))
	c.Apply(chunk(8, 1, 1, map[string]any{"type": "block-start", "index": 2, "blockType": "tool-call", "id": "c1", "name": "bash"}))
	c.Apply(chunk(9, 1, 1, map[string]any{"type": "tool-call-delta", "index": 2, "argumentsDelta": `{"command":`}))
	c.Apply(chunk(10, 1, 1, map[string]any{"type": "tool-call-delta", "index": 2, "argumentsDelta": `"ls"}`}))
	c.Apply(chunk(11, 1, 1, map[string]any{"type": "usage", "index": 0, "usage": map[string]any{"inputTokens": 100, "outputTokens": 7}}))

	if got := kinds(c); len(got) != 4 || got[1] != ItemThinking || got[2] != ItemAssistant || got[3] != ItemTool {
		t.Fatalf("live kinds = %v", got)
	}
	if c.Items[2].Text != "Hello" || !c.Items[2].Streaming {
		t.Fatalf("live text = %q streaming=%v", c.Items[2].Text, c.Items[2].Streaming)
	}
	if c.Items[3].Tool.Args != `{"command":"ls"}` || c.Items[3].Tool.Status != ToolPending {
		t.Fatalf("live tool = %+v", c.Items[3].Tool)
	}
	if c.Usage.OutputTokens != 7 {
		t.Fatalf("usage = %+v", c.Usage)
	}

	// Durable settlement replaces the live rows.
	c.Apply(ev(12, "assistant/message", map[string]any{"turn": 1, "step": 1, "message": map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "reasoning", "text": "thinking done"},
			map[string]any{"type": "text", "text": "Hello"},
			map[string]any{"type": "tool-call", "id": "c1", "name": "bash", "arguments": `{"command":"ls"}`},
		},
	}}))
	if got := kinds(c); len(got) != 4 {
		t.Fatalf("settled kinds = %v", got)
	}
	for _, it := range c.Items[1:] {
		if it.Streaming {
			t.Fatalf("row %s still streaming", it.Key)
		}
	}
	tool := c.Items[3]
	if tool.Tool.Status != ToolRunning {
		t.Fatalf("settled tool status = %d", tool.Tool.Status)
	}
	c.Apply(ev(13, "tool/call", map[string]any{"callId": "c1", "name": "bash", "arguments": `{"command":"ls"}`}))
	c.Apply(ev(14, "tool/result", map[string]any{"callId": "c1", "name": "bash", "message": map[string]any{
		"role":    "user",
		"content": []any{map[string]any{"type": "tool-result", "toolCallId": "c1", "content": []any{map[string]any{"type": "text", "text": "a.go\nb.go"}}}},
	}}))
	if len(c.Items) != 4 || tool.Tool.Status != ToolDone || tool.Tool.Output != "a.go\nb.go" {
		t.Fatalf("tool after result: items=%d %+v", len(c.Items), tool.Tool)
	}
	c.Apply(ev(15, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}))
	if c.Running || len(c.Items) != 4 {
		t.Fatalf("turn/end: running=%v items=%d", c.Running, len(c.Items))
	}
}

func TestConversationIgnoresReplayedSeqs(t *testing.T) {
	c := NewConversation("s1")
	c.ApplyFrame(FollowFrame{Type: "snapshot", Cursor: 2, Records: []FollowRecord{
		{Type: "event", Event: ev(1, "user/message", map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "a"}}, "source": map[string]any{"kind": "user"}})},
		{Type: "event", Event: ev(2, "session/title", map[string]any{"title": "T"})},
	}})
	e := ev(1, "user/message", map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "a"}}, "source": map[string]any{"kind": "user"}})
	c.ApplyFrame(FollowFrame{Type: "event", SessionID: "s1", Seq: 1, Event: &e})
	other := ev(3, "user/message", map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "x"}}, "source": map[string]any{"kind": "user"}})
	c.ApplyFrame(FollowFrame{Type: "event", SessionID: "other", Seq: 3, Event: &other})
	if len(c.Items) != 1 || c.Title != "T" {
		t.Fatalf("items=%d title=%q", len(c.Items), c.Title)
	}
}

func TestConversationTurnEndReasons(t *testing.T) {
	c := NewConversation("s1")
	c.Apply(ev(1, "turn/start", map[string]any{"turn": 1}))
	c.Apply(chunk(2, 1, 1, map[string]any{"type": "block-start", "index": 0, "blockType": "text"}))
	c.Apply(ev(3, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "error", "error": map[string]any{"message": "boom", "code": "X"}}}))
	if len(c.Items) != 1 || c.Items[0].Kind != ItemError || c.Items[0].Text != "boom" {
		t.Fatalf("items = %+v", c.Items)
	}
}

func TestPipeDeliversInOrderThenCloses(t *testing.T) {
	p := newPipe[int]()
	for i := 0; i < 1000; i++ {
		p.Push(i)
	}
	p.Finish()
	n := 0
	for v := range p.out {
		if v != n {
			t.Fatalf("got %d want %d", v, n)
		}
		n++
	}
	if n != 1000 {
		t.Fatalf("delivered %d", n)
	}
}

// A reasoning block keeps its block-start → block-end duration when the
// durable message replaces the live rows.
func TestThinkingDurationSurvivesSettlement(t *testing.T) {
	c := NewConversation("s1")
	c.Apply(ev(1, "turn/start", map[string]any{"turn": 1}))
	c.Apply(chunk(2, 1, 1, map[string]any{"type": "block-start", "index": 0, "blockType": "reasoning"}))
	c.Apply(chunk(3, 1, 1, map[string]any{"type": "reasoning-delta", "index": 0, "text": "hmm"}))
	c.Apply(chunk(9, 1, 1, map[string]any{"type": "block-end", "index": 0}))
	if it := c.Items[0]; it.Streaming || it.ThinkMs != 7000 {
		t.Fatalf("live thinking = streaming %v, %dms", it.Streaming, it.ThinkMs)
	}
	c.Apply(ev(10, "assistant/message", map[string]any{"turn": 1, "step": 1, "message": map[string]any{
		"role":    "assistant",
		"content": []any{map[string]any{"type": "reasoning", "text": "hmm"}, map[string]any{"type": "text", "text": "ok"}},
	}}))
	if it := c.Items[0]; it.Kind != ItemThinking || it.ThinkMs != 7000 {
		t.Fatalf("settled thinking = kind %d, %dms", it.Kind, it.ThinkMs)
	}
}

func TestCatalogControlAndSnapshotOrdering(t *testing.T) {
	small := json.RawMessage(`[{"id":"a"}]`)
	large := json.RawMessage(`[{"id":"a"},{"id":"b"}]`)
	for _, controlFirst := range []bool{true, false} {
		c := NewConversation("p")
		snap := large
		if controlFirst {
			snap = small
			c.ApplyProjection("subagentCatalog", large)
		}
		c.ApplyFrame(FollowFrame{Type: "snapshot", Projections: &Projections{Values: map[string]json.RawMessage{"subagentCatalog": snap}}})
		c.ApplyProjection("subagentCatalog", small)
		if len(c.Children) != 2 || string(c.Projections["subagentCatalog"]) != string(large) {
			t.Fatal(c.Children)
		}
	}
}

func TestRouteControlCut(t *testing.T) {
	s := &Store{Conv: NewConversation("s")}
	push := func(seq int64, provider string) {
		raw, _ := json.Marshal(ProjectionFrame{Type: "projection", SessionID: "s", Seq: &seq, Key: "modelSelection", Value: json.RawMessage(`{"override":{"provider":"` + provider + `","model":"same"}}`)})
		s.handleControl(StreamItem{Value: raw})
	}
	snap := func(seq int64) {
		raw, _ := json.Marshal(FollowFrame{Type: "snapshot", Header: &SessionHeader{ID: "s"}, Cursor: seq, DefaultModel: &ModelRef{Provider: "B", Model: "same"}, Projections: &Projections{AsOfSeq: seq, Values: map[string]json.RawMessage{"modelSelection": json.RawMessage(`{"override":null,"lastUsed":{"provider":"A","model":"same"}}`)}}})
		s.handleFollow(StreamItem{Value: raw})
	}
	snap(10)
	for _, n := range []int64{2, 6, 10} {
		push(n, "A")
		if s.ModelLabel() != "B/same" {
			t.Fatalf("stale %d: %s", n, s.ModelLabel())
		}
	}
	push(12, "A")
	push(11, "B")
	snap(11)
	if s.ModelLabel() != "A/same" {
		t.Fatal("lost newer control")
	}
	snap(13)
	if s.ModelLabel() != "B/same" {
		t.Fatal("reset ignored")
	}
}
