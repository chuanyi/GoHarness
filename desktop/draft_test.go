package main

import (
	"testing"
	"testing/synctest"
	"time"

	"go-harness/tui/client"
)

func TestDraftDebounceDropsStaleCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s workbenchSaver
		queued := make(chan func(), 3)
		post := func(f func()) { queued <- f }
		writes := 0
		save := func() { writes++; s.cancel() }
		s.debounce(post, save)
		time.Sleep(400 * time.Millisecond)
		s.debounce(post, save)
		time.Sleep(499 * time.Millisecond)
		synctest.Wait()
		if len(queued) != 0 {
			t.Fatal("saved before typing stopped")
		}
		time.Sleep(time.Millisecond)
		stale := <-queued
		s.debounce(post, save)
		stale()
		if writes != 0 {
			t.Fatal("stale callback saved during typing")
		}
		(<-queued)()
		if writes != 1 {
			t.Fatalf("writes = %d", writes)
		}
		s.debounce(post, save)
		late := <-queued
		s.finish()
		late()
		if writes != 1 {
			t.Fatal("callback survived shutdown")
		}
	})
}

func draftDesktop(t *testing.T) *desktop {
	a := newDesktop(t.TempDir(), "")
	a.readWorkbench(a.cwd)
	a.store = client.NewStore(nil, a.cwd)
	t.Cleanup(a.close)
	return a
}

func TestDraftSwitchAndExitPersistLatest(t *testing.T) {
	a := draftDesktop(t)
	a.focusID = "A"
	for _, text := range []string{"old", "new", "最后一版\n "} {
		a.input = text
		a.trackDraft()
		a.rememberThread()
	}
	a.focusID = "B"
	a.input = "second"
	a.trackDraft()
	a.close()
	b := newDesktop(a.cwd, "")
	b.readWorkbench(a.cwd)
	if b.resume != "B" || b.views["A"].Draft != "最后一版\n " || b.views["B"].Draft != "second" {
		t.Fatalf("restored %q %#v", b.resume, b.views)
	}
}

func TestDraftClearAndSendReceipts(t *testing.T) {
	a := draftDesktop(t)
	a.focusID = "B"
	a.views["A"] = sessionView{Draft: "sent", Anchor: "e1"}
	a.input = "new"
	a.trackDraft()
	a.clearSentDraft("B", "old")
	a.clearSentDraft("A", "sent")
	if a.input != "new" || a.views["B"].Draft != "new" || a.views["A"] != (sessionView{Anchor: "e1"}) {
		t.Fatalf("late receipts changed unrelated state: %q %#v", a.input, a.views)
	}
	a.setDraft("C", "newer")
	a.clearSentDraft("C", "older")
	a.clearSentDraft("B", "new")
	if a.input != "" {
		t.Fatal("sent text remains")
	}
	a.focusID = "D"
	a.setDraft("D", "erase")
	a.input = ""
	a.trackDraft()
	// Drain only autosaves. A normal exit snapshot would mask missed clears.
	a.workbench.finish()
	a.closed = true
	b := newDesktop(a.cwd, "")
	b.readWorkbench(a.cwd)
	if len(b.views) != 2 || b.views["A"] != (sessionView{Anchor: "e1"}) || b.views["C"].Draft != "newer" {
		t.Fatalf("restored %#v", b.views)
	}
}
