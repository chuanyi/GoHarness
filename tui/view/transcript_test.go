package view

import (
	"strings"
	"testing"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

func render(items []*client.Item, width int, expanded bool) string {
	return plain(Transcript(items, width, expanded, &renderCtx{md: newMDCache()}), width)
}

func mustContain(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Fatalf("missing %q in:\n%s", w, out)
		}
	}
}

func TestTranscriptClaudeCodeLayout(t *testing.T) {
	items := []*client.Item{
		{Key: "u", Kind: client.ItemUser, Text: "列出当前目录的文件"},
		{Key: "th", Kind: client.ItemThinking, Text: "The user wants a listing.", ThinkMs: 8200},
		{Key: "th2", Kind: client.ItemThinking, Text: "Still thinking about it.", Streaming: true},
		{Key: "a", Kind: client.ItemAssistant, Text: "I'll list the **files** now."},
		{Key: "t", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "bash", Args: `{"command":"ls -la"}`, Status: client.ToolDone, Output: "a.go\nb.go\nc.go\nd.go\ne.go"}},
		{Key: "t2", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "read", Args: `{"file_path":"x.go"}`, Status: client.ToolRunning}},
		{Key: "n", Kind: client.ItemNotice, Text: "Interrupted by user"},
	}
	out := render(items, 60, false)
	mustContain(t, out,
		"❯ 列出当前目录的文件",
		"● I'll list the files now.",
		"● Bash(ls -la)",
		"  ⎿  a.go",
		"… +2 lines (ctrl+o to expand)",
		"● Read(x.go)",
		"  ⎿  Running…",
		"  ⎿  Interrupted by user",
	)
	// Reasoning never shows in the transcript, not even under ctrl+o.
	expanded := render(items, 60, true)
	mustContain(t, expanded, "e.go")
	for _, o := range []string{out, expanded} {
		if strings.Contains(o, "Thought") || strings.Contains(o, "The user wants") || strings.Contains(o, "Still thinking") {
			t.Fatalf("thinking shown:\n%s", o)
		}
	}
}

// Long rows must wrap onto every line (go-tui's auto min-width would pin
// a flex child to its full intrinsic width; templates set min-w-0).
func TestTranscriptWrapsLongRows(t *testing.T) {
	long := "short words that wrap around because the width is small enough to force several lines here"
	items := []*client.Item{
		{Key: "u", Kind: client.ItemUser, Text: long},
		{Key: "t", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "bash", Args: `{"command":"x"}`, Status: client.ToolDone, Output: long}},
	}
	out := render(items, 40, false)
	if n := strings.Count(out, "several"); n != 2 {
		t.Fatalf("wrapped text lost (want 2 'several', got %d):\n%s", n, out)
	}
	mustContain(t, out, "lines here")
}

func TestToolRenderers(t *testing.T) {
	items := []*client.Item{
		{Key: "todo", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "todo_write", Status: client.ToolDone,
			Args: `{"todos":[{"content":"写周报","status":"completed"},{"content":"开会","status":"in_progress"},{"content":"发邮件","status":"pending"}]}`}},
		{Key: "edit", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "edit", Status: client.ToolDone,
			Args: `{"file_path":"/src/a.go","old_string":"x := 1\ny := 2","new_string":"x := 1\ny := 3\nz := 4"}`}},
		{Key: "write", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "write", Status: client.ToolDone,
			Args: `{"file_path":"/src/b.go","content":"package b\n"}`}},
		{Key: "read", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "read", Status: client.ToolDone,
			Args: `{"file_path":"/src/c.go"}`, Output: "1\n2\n3"}},
		{Key: "fail", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "bash", Status: client.ToolFailed,
			Args: `{"command":"rm"}`, Output: "tool not approved: approval rejected"}},
	}
	out := render(items, 70, false)
	mustContain(t, out,
		"● Update(/src/a.go)", "Updated a.go with 2 additions and 1 removal", "- y := 2", "+ y := 3", "+ z := 4", "  x := 1",
		"● Write(/src/b.go)", "Wrote 1 line to b.go", "+ package b",
		"● Read(/src/c.go)", "Read 3 lines",
		"● Bash(rm)", "tool not approved",
	)
	// todo_write rows are left to the todo panel above the composer.
	if strings.Contains(out, "Todos") || strings.Contains(out, "写周报") {
		t.Fatalf("todo_write row rendered:\n%s", out)
	}
}

// Diff lines and user prompts paint their background across the whole
// row, not just under the text (Claude Code's full-width bands).
func TestBackgroundBandsFillTheRow(t *testing.T) {
	// Sprint negotiates colors from the process environment, including on CI.
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	checkBackgroundBands(t, true)

	t.Setenv("COLORTERM", "")
	t.Setenv("TERM", "dumb")
	checkBackgroundBands(t, false)
}

func checkBackgroundBands(t *testing.T, rgb bool) {
	t.Helper()
	const width = 40
	items := []*client.Item{
		{Key: "u", Kind: client.ItemUser, Text: "列出文件"},
		{Key: "edit", Kind: client.ItemTool, Tool: &client.ToolCall{Name: "edit", Status: client.ToolDone,
			Args: `{"file_path":"/src/a.go","old_string":"x := 1\ny := 2","new_string":"x := 1\ny := 3"}`}},
	}
	raw := tui.Sprint(Transcript(items, width, false, &renderCtx{md: newMDCache()}), tui.WithPrintWidth(width))
	for _, want := range []string{"❯ 列出文件", "- y := 2", "+ y := 3"} {
		found := false
		for _, l := range strings.Split(raw, "\n") {
			text := ansiRE.ReplaceAllString(l, "")
			if !strings.Contains(text, want) {
				continue
			}
			found = true
			if w := cells(text); w != width {
				t.Fatalf("%q band is %d cells wide (want %d): %q", want, w, width, l)
			}
			if got := strings.Contains(l, "48;2;"); got != rgb {
				t.Fatalf("%q RGB background = %t, want %t: %q", want, got, rgb, l)
			}
		}
		if !found {
			t.Fatalf("missing %q in:\n%s", want, raw)
		}
	}
}

func cells(s string) int {
	n := 0
	for _, r := range s {
		n += tui.RuneWidth(r)
	}
	return n
}
