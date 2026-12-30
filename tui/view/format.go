package view

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// Palette (Claude Code–like: orange accent, dim chrome).
var (
	colAccent = tui.RGBColor(0xD7, 0x77, 0x57)
	colDim    = tui.BrightBlack
	colOK     = tui.Green
	colErr    = tui.Red
	// colRule is Claude Code's prompt-box rule gray (sampled #888888).
	colRule = tui.RGBColor(0x88, 0x88, 0x88)
)

func styleAccent() tui.Style { return tui.NewStyle().Foreground(colAccent) }
func styleDim() tui.Style    { return tui.NewStyle().Foreground(colDim) }

// User prompt rows (sampled from Claude Code: #373737 band, #999999 ❯,
// near-white text).
func styleUserBg() tui.Style     { return tui.NewStyle().Background(tui.RGBColor(0x37, 0x37, 0x37)) }
func styleUserPrompt() tui.Style { return tui.NewStyle().Foreground(tui.RGBColor(0x99, 0x99, 0x99)) }
func styleUserText() tui.Style   { return tui.NewStyle().Foreground(tui.BrightWhite) }

// styleComposerRule colors the rules above and below the composer.
func styleComposerRule() tui.Style { return tui.NewStyle().Foreground(colRule) }

// bulletStyle colors a tool's ● by status.
func bulletStyle(it *client.Item) tui.Style {
	if it.Tool == nil {
		return tui.NewStyle()
	}
	switch it.Tool.Status {
	case client.ToolDone:
		return tui.NewStyle().Foreground(colOK)
	case client.ToolFailed:
		return tui.NewStyle().Foreground(colErr)
	default:
		return styleDim()
	}
}

// toolTitle renders `Name(primary argument)`.
func toolTitle(t *client.ToolCall) string {
	name := t.Name
	if name == "" {
		name = "tool"
	}
	arg := primaryArg(t.Args)
	if arg == "" {
		return displayToolName(name)
	}
	return displayToolName(name) + "(" + arg + ")"
}

// displayToolName maps harness tool ids to Claude Code–style labels.
func displayToolName(name string) string {
	switch name {
	case "bash", "pwsh", "shell":
		return "Bash"
	case "read_file", "read":
		return "Read"
	case "write_file", "write":
		return "Write"
	case "str_replace_editor", "edit_file", "edit":
		return "Update"
	case "todo_write":
		return "Update Todos"
	case "grep", "fs_search", "search_files":
		return "Search"
	case "glob", "list_directory":
		return "List"
	case "web_fetch":
		return "Fetch"
	case "web_search":
		return "Web Search"
	case "subagent", "subagent_fork", "task", "spawn_agent":
		return "Task"
	case "exit_plan_mode":
		return "Plan"
	}
	return name
}

// primaryArg picks the most telling argument for the one-line title.
func primaryArg(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return truncate(oneLine(raw), 80)
	}
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt"} {
		if v, ok := m[k].(string); ok && v != "" {
			return truncate(oneLine(v), 80)
		}
	}
	if _, ok := m["todos"]; ok {
		return ""
	}
	for _, v := range m {
		if s, ok := v.(string); ok && s != "" {
			return truncate(oneLine(s), 80)
		}
	}
	return ""
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", " ⏎ ")
	return s
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// elapsed formats a duration in seconds like Claude Code's spinner.
func elapsed(ms int64) string {
	s := ms / 1000
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm %ds", s/60, s%60)
}

// tokens formats a token count compactly (1.2k).
func tokens(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
}

func mdTheme() tui.MarkdownTheme {
	theme := tui.DefaultMarkdownTheme()
	theme.CodeBlockBorder = tui.BorderNone
	return theme
}

// inner is the width left after an n-cell gutter (never below 10).
func inner(width, n int) int {
	if width-n < 10 {
		return 10
	}
	return width - n
}

func commandStyle(it *client.Item) tui.Style {
	if it.Failed {
		return tui.NewStyle().Foreground(colErr)
	}
	return styleDim()
}

// visibleItems drops rows the transcript does not show: reasoning (as in
// Claude Code; the spinner says "Thinking…" while it streams) and
// todo_write calls (the todo panel above the composer shows them).
func visibleItems(items []*client.Item) []*client.Item {
	out := items[:0:0]
	for _, it := range items {
		if hiddenItem(it) {
			continue
		}
		out = append(out, it)
	}
	return out
}

func hiddenItem(it *client.Item) bool {
	switch it.Kind {
	case client.ItemThinking:
		return true
	case client.ItemTool:
		return it.Tool != nil && it.Tool.Name == "todo_write"
	}
	return false
}
