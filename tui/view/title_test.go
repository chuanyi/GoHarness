package view

import (
	"testing"
	"time"

	"go-harness/tui/client"
)

func TestTitleFor(t *testing.T) {
	cases := []struct {
		running bool
		elapsed time.Duration
		want    string
	}{
		{false, 0, "✳ Go Harness"},
		{false, 5 * time.Second, "✳ Go Harness"},
		{true, 0, "◐ Go Harness"},
		{true, 999 * time.Millisecond, "◐ Go Harness"},
		{true, time.Second, "◑ Go Harness"},
		{true, 2 * time.Second, "◐ Go Harness"},
	}
	for _, c := range cases {
		if got := titleFor(c.running, c.elapsed); got != c.want {
			t.Errorf("titleFor(%v, %v) = %q, want %q", c.running, c.elapsed, got, c.want)
		}
	}
}

// The title is written only when it changes: once on startup, once a
// second while running, and once when the turn ends; each turn restarts
// on the first half-moon.
func TestUpdateTitleWritesOnChange(t *testing.T) {
	conv := client.NewConversation("s1")
	r := newTestRoot(conv)
	var got []string
	r.setTitle = func(s string) { got = append(got, s) }

	t0 := time.Now()
	step := func(running bool, at time.Duration) {
		conv.Running = running
		title, changed := r.title.next(conv.Running, t0.Add(at))
		if changed {
			r.setTitle(title)
		}
	}
	step(false, 0)
	step(false, 120*time.Millisecond) // idle: no rewrite
	step(true, 200*time.Millisecond)  // turn starts
	step(true, 900*time.Millisecond)  // same second: no rewrite
	step(true, 1200*time.Millisecond) // flip
	step(true, 2200*time.Millisecond) // flip back
	step(false, 2300*time.Millisecond)
	step(true, 2900*time.Millisecond) // next turn starts on ◐ again

	want := []string{"✳ Go Harness", "◐ Go Harness", "◑ Go Harness", "◐ Go Harness", "✳ Go Harness", "◐ Go Harness"}
	if len(got) != len(want) {
		t.Fatalf("writes = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("writes = %q, want %q", got, want)
		}
	}
}

// Viewing a finished subagent must not flip the title to idle while the
// root session's turn is still running.
func TestUpdateTitleFollowsRootSession(t *testing.T) {
	conv := client.NewConversation("s1")
	conv.Running = true
	r := newTestRoot(conv)
	r.viewChild = "child-not-running"
	var last string
	r.setTitle = func(s string) { last = s }
	r.updateTitle()
	if last != "◐ Go Harness" {
		t.Fatalf("title = %q, want running", last)
	}
}
