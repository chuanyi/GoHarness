package main

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestLatestContentStreamAndReplay(t *testing.T) {
	conv := client.NewConversation("A")
	var hint latestContent
	apply := func(seq int64, kind, data string, want bool) {
		t.Helper()
		conv.Apply(client.Event{Seq: seq, Type: kind, Data: []byte(data)})
		hint.observe(conv, false)
		if hint.added != want {
			t.Fatalf("%d %s: added=%t, want %t", seq, kind, hint.added, want)
		}
	}
	const start = `{"turn":1,"step":1,"chunk":{"type":"block-start","blockType":"text"}}`
	const delta = `{"turn":1,"step":1,"chunk":{"type":"text-delta","text":"hello"}}`
	const commit = `{"turn":1,"step":1,"message":{"content":[{"type":"text","text":"hello"}]}}`
	apply(1, "assistant/chunk", start, false)
	apply(2, "assistant/chunk", delta, true)
	apply(2, "assistant/chunk", delta, true)
	hint.observe(conv, true)
	hint.observe(conv, false)
	apply(2, "assistant/chunk", delta, false)
	apply(3, "assistant/chunk", `{"turn":1,"step":1,"chunk":{"type":"text-delta","text":" "}}`, false)
	apply(4, "assistant/message", commit, false)
	apply(5, "turn/end", `{"turn":1,"reason":{"kind":"completed"}}`, false)
	apply(6, "turn/start", `{"turn":2}`, false)
	apply(7, "assistant/message", `{"turn":2,"step":1,"message":{"content":[{"type":"text","text":"hello"}]}}`, true)
	hint.observe(conv, true)
	if hint.added || hint.ready {
		t.Fatal("reaching end must clear the hint")
	}
}

func TestLatestContentToolResult(t *testing.T) {
	conv := client.NewConversation("A")
	var hint latestContent
	hint.observe(conv, false)
	call := client.Event{Seq: 1, Type: "tool/call", Data: []byte(`{"turn":1,"step":1,"callId":"c","name":"read"}`)}
	conv.Apply(call)
	hint.observe(conv, false)
	if !hint.added {
		t.Fatal("missing tool progress")
	}
	hint.observe(conv, true)
	hint.observe(conv, false)
	conv.Apply(call)
	hint.observe(conv, false)
	if hint.added {
		t.Fatal("replayed tool call")
	}
	conv.Apply(client.Event{Seq: 2, Type: "tool/result", Data: call.Data})
	hint.observe(conv, false)
	if !hint.added || len(conv.Items) != 1 {
		t.Fatal("result on existing row must notify")
	}
}

func TestLatestContentSessionSwitchAndManualFollow(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	show := func(id string, count int) {
		a.changeFocus(a.cwd)
		a.focusID, a.lastID = id, id
		a.restoreAnchor = a.views[id].Anchor
		conv := client.NewConversation(id)
		for i := 1; i <= count; i++ {
			conv.Items = append(conv.Items, &client.Item{Kind: client.ItemAssistant, Key: fmt.Sprintf("e%d.0", i), Text: fmt.Sprintf("%s-%d", id, i)})
		}
		conv.Cursor = int64(count)
		a.store.Conv = conv
	}
	show("A", 40)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, a.conversation(), 1000) })
	}, 1000, 400)
	check := func(end, added bool) {
		t.Helper()
		tt.Frame()
		if a.thread.AtEnd() != end || a.latest.added != added {
			t.Fatalf("%s: end=%v, added=%v", a.focusID, a.thread.AtEnd(), a.latest.added)
		}
	}
	check(true, false)
	tt.Scroll(300, 180, 0, -425)
	check(false, false)
	show("B", 40)
	check(true, false)
	tt.Scroll(300, 180, 0, -425)
	check(false, false)
	show("A", 41)
	check(false, true)
	show("B", 40)
	check(false, false)
	show("A", 41)
	check(false, true)
	tt.Scroll(300, 180, 0, 2000)
	check(true, false)
	a.store.Conv.Apply(client.Event{Seq: 42, Type: "assistant/message", Data: []byte(`{"turn":2,"step":1,"message":{"content":[{"type":"text","text":"next"}]}}`)})
	check(true, false)
	tt.Scroll(300, 180, 0, -425)
	check(false, false)
}
