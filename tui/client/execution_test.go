package client

import "testing"

func TestExecutionReplay(t *testing.T) {
	step := map[string]any{"turn": 1, "step": 1}
	call := func(id, name string) map[string]any {
		return map[string]any{"turn": 1, "step": 1, "callId": id, "name": name}
	}
	live := NewConversation("a")
	var records []FollowRecord
	for _, tt := range []struct {
		event Event
		phase ExecutionPhase
		tool  string
	}{
		{ev(1, "turn/start", step), Processing, ""},
		{ev(2, "step/start", step), Processing, ""},
		{ev(3, "request/header", step), WaitingForReply, ""},
		{chunk(4, 1, 1, map[string]any{"type": "reasoning-delta", "text": ""}), WaitingForReply, ""},
		{chunk(5, 1, 1, map[string]any{"type": "reasoning-delta", "text": "x"}), Reasoning, ""},
		{chunk(6, 1, 1, map[string]any{"type": "block-end"}), Processing, ""},
		{chunk(7, 1, 1, map[string]any{"type": "text-delta", "text": "x"}), Generating, ""},
		{chunk(8, 1, 1, map[string]any{"type": "block-start", "blockType": "tool-call"}), PreparingTool, ""},
		{ev(9, "assistant/message", step), Processing, ""},
		{ev(10, "tool/call", call("a", "bash")), RunningTool, "bash"},
		{ev(11, "tool/call", call("b", "read")), RunningTool, ""},
		{ev(12, "tool/result", call("a", "bash")), RunningTool, "read"},
		{ev(13, "tool/result", call("b", "read")), Processing, ""},
		{ev(14, "step/end", step), Processing, ""},
		{ev(15, "step/start", map[string]int{"turn": 1, "step": 2}), Processing, ""},
		{ev(16, "request/header", step), Processing, ""},
		{ev(17, "request/header", map[string]int{"turn": 1, "step": 2}), WaitingForReply, ""},
		{ev(18, "turn/end", step), Processing, ""},
		{ev(19, "turn/start", map[string]int{"turn": 2}), Processing, ""},
		{ev(20, "tool/call", call("a", "bash")), Processing, ""},
	} {
		live.Apply(tt.event)
		records = append(records, FollowRecord{Event: tt.event})
		replay := NewConversation("a")
		replay.IncludeArtifacts = true
		replay.ApplyFrame(FollowFrame{Type: "snapshot", Records: records})
		replay.Apply(tt.event)
		for _, c := range []*Conversation{live, replay} {
			phase, tool := c.Execution()
			if phase != tt.phase || (tool == nil) != (tt.tool == "") || tool != nil && tool.Name != tt.tool {
				t.Fatalf("seq %d: got %v %+v, want %v %s", tt.event.Seq, phase, tool, tt.phase, tt.tool)
			}
		}
	}
}
