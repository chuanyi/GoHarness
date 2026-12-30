package main

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestPrependingHistoryKeepsVisibleMessage(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	a.focusID, a.lastID = "A", "A"
	conv := client.NewConversation("A")
	a.store.Conv = conv
	for i := 0; i < 40; i++ {
		key := fmt.Sprintf("e%d.0", i)
		conv.Items = append(conv.Items, &client.Item{Kind: client.ItemUser, Key: key, Text: key})
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, conv, 800) })
	}, 800, 400)
	tt.Frame()
	tt.Scroll(300, 180, 0, -655)
	tt.Frame()
	first, _ := a.thread.Visible()
	if first <= 0 || a.thread.AtEnd() {
		t.Fatal("expected to be in history")
	}
	label := conv.Items[first+1].Text
	before, ok := tt.Find(label)
	if !ok {
		t.Fatal(label)
	}
	a.history = []*client.Item{{Kind: client.ItemUser, Key: "e-1.0", Text: "older"}}
	a.threadDisplay = transcriptDisplay{}
	tt.Frame()
	if a.latest.added {
		t.Fatal("loading history must not flag new content")
	}
	after, ok := tt.Find(label)
	if !ok || before.Y != after.Y {
		t.Fatalf("prepend moved %s from %v to %v", label, before.Y, after.Y)
	}
}
