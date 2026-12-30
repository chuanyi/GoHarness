package main

import (
	"encoding/json"
	"slices"
	"testing"

	"go-harness/tui/client"
	"go-harness/util/wire"
)

func TestInlineChildrenReplay(t *testing.T) {
	events := [][2]string{
		{"turn/start", `{"turn":1}`},
		{"tool/call", `{"turn":1,"step":1,"callId":"first","name":"workflow"}`},
		{"tool-workflow/run-start", `{"runId":"r"}`},
		{"tool-workflow/agent-start", `{"runId":"r","seq":1,"childId":"a"}`},
		{"tool/call", `{"turn":1,"step":1,"callId":"second","name":"workflow"}`},
		{"tool-workflow/run-start", `{"runId":"s"}`},
		{"tool-workflow/agent-start", `{"runId":"s","seq":1,"childId":"b"}`},
		{"tool-workflow/agent-end", `{"runId":"s","seq":1,"outcome":"` + wire.Canceled + `"}`},
		{"assistant/message", `{"turn":1,"step":2,"message":{"content":[{"type":"text","text":"reply"}]}}`},
		{"turn/end", `{"turn":1,"reason":{"kind":"completed"}}`},
		{"turn/start", `{"turn":2}`},
		{"tool/call", `{"turn":2,"step":1,"callId":"first","name":"workflow"}`},
		{"tool-workflow/run-start", `{"runId":"t"}`},
		{"tool-workflow/agent-start", `{"runId":"t","seq":1,"childId":"c"}`},
		{"tool-workflow/agent-end", `{"runId":"r","seq":1,"outcome":"failed"}`},
		{"tool-workflow/agent-start", `{"runId":"t","seq":2,"childId":"d"}`},
		{"tool-workflow/agent-end", `{"runId":"t","seq":2,"outcome":"future"}`},
		{"tool/result", `{"turn":2,"step":2,"callId":"x","name":"subagent","value":{"kind":"foreground","runId":"e"}}`},
		{"tool/result", `{"turn":2,"step":3,"callId":"y","name":"subagent","value":{"kind":"continuable","subagentId":"f"}}`},
		{"tool-workflow/agent-start", `{"runId":"orphan","seq":1,"childId":"g"}`},
	}
	for cut := 0; cut < len(events); cut++ {
		a := newDesktop("", "")
		old, c := client.NewConversation("parent"), client.NewConversation("parent")
		old.IncludeArtifacts = true
		c.IncludeArtifacts = true
		for i, e := range events {
			dst := c
			if i < cut {
				dst = old
			}
			ev := client.Event{Seq: int64(i + 1), Type: e[0], Data: json.RawMessage(e[1]), Time: int64(i + 1)}
			dst.Apply(ev)
			dst.Apply(ev)
		}
		a.history = old.Items
		a.historyTiming = old.TurnTimings
		a.historyChildren = old.ChildEvents
		for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "c"} {
			c.Children = append(c.Children, client.ChildRef{ID: id, Label: "same"})
		}
		for _, expanded := range []bool{false, true} {
			a.threadDisplay = transcriptDisplay{}
			a.expandedTurns[turnGroupKey{"parent", "e9.0"}] = expanded
			var ids []string
			var states []childStatus
			for _, r := range a.transcriptRows(c) {
				for _, task := range r.children {
					if (task.turn == 1) != (r.group != nil) {
						t.Fatalf("cut %d wrong anchor %+v", cut, task)
					}
					ids = append(ids, task.ref.ID)
					states = append(states, task.status)
				}
			}
			if !slices.Equal(ids, []string{"a", "b", "c", "d", "e", "f"}) || !slices.Equal(states, []childStatus{childFailed, childCancelled, childRunning, childUnknown, childCompleted, childUnknown}) {
				t.Fatalf("cut %d: %v %v", cut, ids, states)
			}
		}
	}
}

func TestInlineChildrenHover(t *testing.T) {
	a := newDesktop("", "")
	var tasks []turnChild
	for i, id := range []string{"abcde1", "abcde2", "x", "y", "z"} {
		tasks = append(tasks, turnChild{ref: client.ChildRef{ID: id, Label: "same"}, status: []childStatus{childCompleted, childRunning, childFailed, childCancelled, childFailed}[i]})
	}
	if childLabel(tasks[0], tasks) == childLabel(tasks[1], tasks) {
		t.Fatal("short code collision")
	}
	var h childHover
	key := childGroupKey{"a", 1}
	first := h.stabilize(key, a.orderedChildren(tasks, true), true)
	if first[2].status != childRunning {
		t.Fatal(first)
	}
	tasks[0].status = childFailed
	frozen := h.stabilize(key, a.orderedChildren(tasks, true), true)
	for i := range first {
		if frozen[i].ref.ID != first[i].ref.ID {
			t.Fatal(frozen)
		}
	}
	if frozen[4].status != childFailed {
		t.Fatal("stale status")
	}
	if h.stabilize(key, a.orderedChildren(tasks, true), false)[0].ref.ID != "abcde1" {
		t.Fatal("order not released")
	}
}

func TestInlineChildrenMissingEvidence(t *testing.T) {
	a := newDesktop("", "")
	c := client.NewConversation("parent")
	c.IncludeArtifacts = true
	c.Children = []client.ChildRef{{ID: "one"}, {ID: "other"}}
	c.ChildEvents = []client.ChildEvent{
		{Kind: "tool-workflow/agent-start", RunID: "r", Seq: 1, ChildID: "one"},
		{Kind: "tool-workflow/run-end", RunID: "r"},
	}
	if a.turnChildren(c)["one"].turn != 0 {
		t.Fatal("orphan action attached")
	}
	c.Apply(client.Event{Seq: 42, Type: "tool/result", Data: json.RawMessage(`{"name":"workflow","callId":"x","step":1,"turn":4,"value":{"runId":"r"}}`)})
	if got := a.turnChildren(c)["one"]; got.turn != 4 || got.live || got.status != childUnknown {
		t.Fatal(got)
	}
	c.Apply(client.Event{Seq: 43, Type: "tool/result", Data: json.RawMessage(`{"name":"subagent","callId":"y","step":1,"turn":5,"value":{"kind":"background","jobId":"other"}}`)})
	if a.turnChildren(c)["other"].turn != 0 {
		t.Fatal("job treated as child")
	}
	c.Apply(client.Event{Seq: 44, Type: "tool/result", Data: json.RawMessage(`{"name":"workflow","callId":"z","step":1,"turn":5,"value":{"runId":"r"}}`)})
	if a.turnChildren(c)["one"].turn != 0 {
		t.Fatal("conflicting evidence attached")
	}
}
