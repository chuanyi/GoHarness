package view

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"go-harness/tui/client"
)

// The inbox also carries subagent reports / settle notices (multi-line,
// agent plumbing). Only the user's own prompts are "queued" (dsh ChatView
// filters source.kind === 'user'), and each queued row is one line — the
// regression was report bodies wrapping under the transcript until the
// composer and footer were pushed off-screen.
func TestQueuedShowsOnlyUserPromptsOneLineEach(t *testing.T) {
	c := client.NewConversation("s")
	inbox, _ := json.Marshal(map[string]any{
		"next-step": []any{
			map[string]any{"role": "user", "source": map[string]any{"kind": "subagent-report", "form": "relay"},
				"content": []any{map[string]any{"type": "text", "text": "Background subagent x reported:\nFILE=a.md\nWORDS=1\nCHARS=2"}}},
			map[string]any{"role": "user", "source": map[string]any{"kind": "subagent-settled", "form": "notice"},
				"content": []any{map[string]any{"type": "text", "text": "Background subagent x finished."}}},
		},
		"next-turn": []any{
			map[string]any{"role": "user", "source": map[string]any{"kind": "user"},
				"content": []any{map[string]any{"type": "text", "text": "line one\nline two\n" + strings.Repeat("long ", 80)}}},
		},
	})
	c.ApplyProjection("inbox", inbox)
	if len(c.Queued) != 1 || !strings.HasPrefix(c.Queued[0], "line one") {
		t.Fatalf("Queued = %q, want only the user prompt", c.Queued)
	}

	r := &Root{store: client.NewStore(nil, ".")}
	r.store.Conv = c
	q := r.queued()
	if len(q) != 1 {
		t.Fatalf("queued rows = %d", len(q))
	}
	if strings.Contains(q[0], "\n") || utf8.RuneCountInString(q[0]) > r.width()-14 {
		t.Fatalf("queued row not clipped to one line: %q", q[0])
	}
}

func TestFooterCountsRunningSubagents(t *testing.T) {
	r := &Root{store: client.NewStore(nil, ".")}
	r.store.Conv = client.NewConversation("s")
	if strings.Contains(r.footerRight(), "running") {
		t.Fatalf("no children yet: %q", r.footerRight())
	}
	for id, running := range map[string]bool{"a": true, "b": true, "c": false} {
		ch := client.NewConversation(id)
		ch.Running = running
		r.store.Children[id] = ch
	}
	if got := r.footerRight(); !strings.Contains(got, "2 agents running") {
		t.Fatalf("footerRight = %q, want 2 agents running", got)
	}
}

// A long multi-line status (e.g. a provider HTTP 400 body) stays on the
// one footer row chromeRows budgets for it.
func TestFooterLeftIsOneRow(t *testing.T) {
	r := &Root{store: client.NewStore(nil, ".")}
	r.store.Status = "session stream ended: " + strings.Repeat("x", 300) + "\nmore"
	got := r.footerLeft()
	if strings.Contains(got, "\n") || utf8.RuneCountInString(got) >= r.width() {
		t.Fatalf("footerLeft not one row: %q", got)
	}
}
