package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestReadingPlaceAcrossSwitches(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	show := func(id string) {
		a.changeFocus(a.cwd)
		a.focusID, a.lastID = id, id
		a.restoreAnchor = a.views[id].Anchor
		conv := client.NewConversation(id)
		for i := 0; i < 40; i++ {
			conv.Items = append(conv.Items, &client.Item{Kind: client.ItemUser, Key: fmt.Sprintf("e%d.0", i), Text: fmt.Sprintf("%s-row-%d", id, i)})
		}
		a.store.Conv = conv
	}
	show("A")
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, a.conversation(), 800) })
	}, 800, 400)
	tt.Frame()
	tt.Scroll(300, 180, 0, -655)
	tt.Frame()
	first, last := a.thread.Visible()
	if first <= 0 || last <= first || a.thread.AtEnd() {
		t.Fatalf("expected middle, got %d..%d", first, last)
	}
	label := fmt.Sprintf("A-row-%d", first+1)
	before, ok := tt.Find(label)
	if !ok {
		t.Fatal(label)
	}
	for n := 1; n <= 5; n++ {
		show("B")
		tt.Frame()
		if !a.thread.AtEnd() {
			t.Fatal("B must follow the end")
		}
		show("A")
		tt.Frame()
		after, found := tt.Find(label)
		got, _ := a.thread.Visible()
		if !found || after.Y != before.Y || got != first {
			t.Fatalf("return %d: first %d -> %d, y %v -> %v", n, first, got, before.Y, after.Y)
		}
	}
	a.thread.ScrollToEnd()
	tt.Frame()
	show("B")
	tt.Frame()
	show("A")
	tt.Frame()
	if !a.thread.AtEnd() || a.views["A"].Anchor != "" {
		t.Fatal("bottom must discard historical position")
	}
}

func TestReadingPlaceRejectsMovedRow(t *testing.T) {
	a := draftDesktop(t)
	a.focusID = "A"
	a.restoreAnchor = "e2"
	a.readingPlaces = []readingPlace{{id: "A", key: "e2", list: &ui.ListState{}}}
	fresh := a.thread
	a.restoreThread(client.NewConversation("A"), []transcriptRow{{item: &client.Item{Key: "e1"}}, {item: &client.Item{Key: "e2"}}})
	if a.thread != fresh || a.restoreAnchor != "" || len(a.readingPlaces) != 0 {
		t.Fatal("changed index must use durable anchor")
	}
}

func TestSwitchWhileReadingStreamingReply(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	show := func(id string) {
		a.changeFocus(a.cwd)
		a.focusID, a.lastID = id, id
		a.restoreAnchor = a.views[id].Anchor
		conv := client.NewConversation(id)
		conv.Items = []*client.Item{{Kind: client.ItemUser, Key: "e1.0", Text: "question"}}
		if id == "A" {
			conv.Items = append(conv.Items, &client.Item{Kind: client.ItemAssistant, Key: "l1.1.0", Streaming: true, Turn: 1, Step: 1, Text: strings.Repeat("line of output ", 500)})
		}
		a.store.Conv = conv
	}
	show("A")
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, a.conversation(), 800) })
	}, 800, 400)
	tt.Frame()
	for range 100 {
		tt.Advance(50 * time.Millisecond)
	}
	tt.Scroll(300, 180, 0, -110)
	tt.Frame()
	old := a.thread
	if first, _ := old.Visible(); first != 1 || old.AtEnd() {
		t.Fatalf("fixture first %d atEnd %t", first, old.AtEnd())
	}
	show("B")
	tt.Frame()
	if a.views["A"].Anchor != "" || !a.thread.AtEnd() {
		t.Fatal("live key must not persist or affect B")
	}
	show("A")
	tt.Frame()
	if a.thread != old || a.thread.AtEnd() {
		t.Fatal("returning to live reply resumed following")
	}
}

func TestDurableInsetAfterPageAndRestart(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	a.focusID, a.lastID = "A", "A"
	conv := client.NewConversation("A")
	a.store.Conv = conv
	for i := 0; i < 50; i++ {
		key := fmt.Sprintf("e%d.0", i)
		text := key
		if i == 12 {
			text = strings.Repeat("long paragraph ", 400)
		}
		conv.Items = append(conv.Items, &client.Item{Kind: client.ItemUser, Key: key, Text: text})
	}
	a.views["A"] = sessionView{Anchor: "e12.0", Inset: 553.25, Draft: "note"}
	a.input = "note"
	a.restoreAnchor = "e12.0"
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, conv, 800) })
	}, 800, 400)
	tt.Frame()
	for i := 0; i < 5; i++ {
		// Prepend before the next layout and persist the last measured key.
		a.history = append(a.history, &client.Item{Kind: client.ItemUser, Key: fmt.Sprintf("e-old-%d", i), Text: "older"})
		a.threadDisplay = transcriptDisplay{}
		a.captureThread()
		if v := a.views["A"]; v.Anchor != "e12.0" || v.Inset != 553.25 || v.Draft != "note" {
			t.Fatalf("cycle %d: %+v", i, v)
		}
		a.thread = &ui.ListState{}
		a.restoreAnchor = a.views["A"].Anchor
		tt.Frame()
		if k, d, ok := a.thread.Anchor(); !ok || k != "e12.0" || d != 553.25 {
			t.Fatalf("cycle %d: %v %v", i, k, d)
		}
	}
}

func TestPendingPagePreservesViewUntilUserScroll(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	a.focusID, a.lastID = "A", "A"
	conv := client.NewConversation("A")
	a.store.Conv = conv
	for i := 0; i < 40; i++ {
		key := fmt.Sprintf("e%d.0", 100+i)
		conv.Items = append(conv.Items, &client.Item{Kind: client.ItemUser, Key: key, Text: key})
	}
	old := sessionView{Anchor: "e7.0", Inset: 37}
	a.views["A"] = old
	a.restoreAnchor, a.paging = old.Anchor, true
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, conv, 800) })
	}, 800, 400)
	tt.Frame()
	a.captureThread()
	if a.views["A"] != old {
		t.Fatal("temporary bottom replaced target")
	}
	tt.Scroll(300, 180, 0, -410)
	tt.Frame()
	a.history = []*client.Item{{Kind: client.ItemUser, Key: old.Anchor, Text: "late"}}
	a.threadDisplay = transcriptDisplay{}
	a.paging = false
	tt.Frame()
	a.captureThread()
	if v := a.views["A"]; a.restoreAnchor != "" || v.Anchor == "" || v.Anchor == old.Anchor {
		t.Fatalf("late page won: %+v", v)
	}
}
