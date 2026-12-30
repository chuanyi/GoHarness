package view

import (
	"encoding/json"
	"testing"

	"go-harness/tui/client"
)

func childConv(running bool, tools int, text string) *client.Conversation {
	c := client.NewConversation("child-1")
	c.Cursor = 5
	c.Running = running
	c.TurnStarted, c.TurnEnded = 1000, 3500
	for i := 0; i < tools; i++ {
		c.Items = append(c.Items, &client.Item{Kind: client.ItemTool, Tool: &client.ToolCall{Name: "bash", Args: `{"command":"ls"}`, Status: client.ToolDone}})
	}
	if text != "" {
		c.Items = append(c.Items, &client.Item{Kind: client.ItemAssistant, Text: text})
	}
	return c
}

func TestSubagentRowShowsChildProgress(t *testing.T) {
	value, _ := json.Marshal(map[string]any{"kind": "continuable", "subagentId": "child-1"})
	row := &client.Item{Key: "t", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "subagent", Status: client.ToolDone,
		Args: `{"description":"look around","prompt":"x"}`, Output: "started subagent child-1", Value: value}}

	running := &renderCtx{md: newMDCache(), child: func(string) *client.Conversation { return childConv(true, 2, "") }}
	out := plain(Transcript([]*client.Item{row}, 70, false, running), 70)
	mustContain(t, out, "● Task(look around)", "Running… · 2 tool uses", "⎿ Bash(ls)")

	done := &renderCtx{md: newMDCache(), child: func(string) *client.Conversation { return childConv(false, 3, "all good") }}
	out = plain(Transcript([]*client.Item{row}, 70, false, done), 70)
	mustContain(t, out, "Done (3 tool uses · 2s)")
	out = plain(Transcript([]*client.Item{row}, 70, true, done), 70)
	mustContain(t, out, "all good")
}

func TestPickerFiltersAndPicks(t *testing.T) {
	picked := ""
	p := &picker{title: "Resume a session", prompt: "Pick:"}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		name := name
		p.items = append(p.items, pickerItem{Label: name, Desc: "1m ago", pick: func() { picked = name }})
	}
	mustContain(t, plain(Dialog(p.dialog(), 60), 60), "Resume a session", "❯ alpha", "beta", "gamma")
	p.key(keyRune('m'))
	p.key(keyRune('m'))
	d := p.dialog()
	if len(d.Choices) != 1 || d.Choices[0].Label != "gamma" {
		t.Fatalf("filtered = %+v", d.Choices)
	}
	if p.key(keyEnter()) {
		t.Fatal("enter should close the picker")
	}
	if picked != "gamma" {
		t.Fatalf("picked %q", picked)
	}
}
