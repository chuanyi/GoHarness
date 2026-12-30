package view

import (
	"strings"
	"testing"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

func copyConv() *client.Conversation {
	conv := client.NewConversation("s1")
	conv.Items = []*client.Item{
		{Kind: client.ItemUser, Text: "first"},
		{Kind: client.ItemAssistant, Text: "reply one"},
		{Kind: client.ItemUser, Text: "second"},
		{Kind: client.ItemThinking, Text: "hmm"},
		{Kind: client.ItemAssistant, Text: "let me look"},
		{Kind: client.ItemTool, Tool: &client.ToolCall{Name: "bash"}},
		{Kind: client.ItemAssistant, Text: "```go\nx := 1\n```"},
		{Kind: client.ItemUser, Text: "tools only"},
		{Kind: client.ItemTool, Tool: &client.ToolCall{Name: "bash"}},
	}
	return conv
}

func TestResponsesGroupByPrompt(t *testing.T) {
	got := responses(copyConv().Items)
	want := []string{"reply one", "let me look\n\n```go\nx := 1\n```"}
	if len(got) != len(want) {
		t.Fatalf("responses = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("responses[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCopyCommand(t *testing.T) {
	r := newTestRoot(copyConv())
	var copied []string
	r.setClipboard = func(s string) error { copied = append(copied, s); return nil }

	r.submit("/copy")
	if len(copied) != 1 || !strings.HasPrefix(copied[0], "let me look") {
		t.Fatalf("/copy copied %q", copied)
	}
	if !strings.Contains(r.hint, "Copied last response") {
		t.Fatalf("hint = %q", r.hint)
	}

	r.submit("/copy 2")
	if len(copied) != 2 || copied[1] != "reply one" {
		t.Fatalf("/copy 2 copied %q", copied)
	}

	r.submit("/copy 3")
	if len(copied) != 2 || !strings.Contains(r.hint, "Only 2") {
		t.Fatalf("/copy 3: copied %q hint %q", copied, r.hint)
	}
	r.submit("/copy x")
	if len(copied) != 2 || !strings.HasPrefix(r.hint, "Usage") {
		t.Fatalf("/copy x: copied %q hint %q", copied, r.hint)
	}
}

// The hint a command sets on Enter must survive the key routing that
// submitted it (route used to clear it after the composer ran).
func TestCopyHintSurvivesEnter(t *testing.T) {
	r := newTestRoot(copyConv())
	r.setClipboard = func(string) error { return nil }
	r.composer.SetText("/copy")
	r.route(tui.KeyEvent{Key: tui.KeyEnter})
	if !strings.Contains(r.footerLeftText(), "Copied last response") {
		t.Fatalf("footer = %q", r.footerLeftText())
	}
	r.route(tui.KeyEvent{Key: tui.KeyRune, Rune: 'x'})
	if r.hint != "" {
		t.Fatalf("typing kept hint %q", r.hint)
	}
}

func TestCopyWithoutResponse(t *testing.T) {
	conv := client.NewConversation("s1")
	conv.Items = nil
	r := newTestRoot(conv)
	r.setClipboard = func(string) error { t.Fatal("clipboard written"); return nil }
	r.submit("/copy")
	if r.hint != "No response to copy yet" {
		t.Fatalf("hint = %q", r.hint)
	}
}

func TestDragShowsSelectHint(t *testing.T) {
	r := newTestRoot(copyConv())
	r.HandleMouse(tui.MouseEvent{Button: tui.MouseLeft, Action: tui.MouseDrag, X: 5, Y: 5})
	if r.hint != selectHint {
		t.Fatalf("hint = %q", r.hint)
	}
}
