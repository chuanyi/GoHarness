package view

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// line is one styled body row.
type line struct {
	Text  string
	Style tui.Style
	Fill  bool // paint Style's background across the whole row (diff lines)
	// Diff rows (Sign != 0) render as columns: the line number
	// right-aligned in NumW cells (NumW 0: no number column), the sign,
	// then Text after Indent blank cells. go-tui's wrapping drops leading
	// and repeated spaces inside a text span, so padding and code
	// indentation cannot live in Text.
	Num    int
	NumW   int
	Sign   byte
	Indent int
	Spans  []tui.TextSpan // syntax-highlighted Text (nil: plain)
}

const collapsedLines = 3
const collapsedDiffLines = 12

var (
	colRemovedBg = tui.RGBColor(0x5c, 0x1f, 0x24)
	colAddedBg   = tui.RGBColor(0x1f, 0x4d, 0x2a)
	styleRemoved = tui.NewStyle().Background(colRemovedBg)
	styleAdded   = tui.NewStyle().Background(colAddedBg)
)

func dimLine(s string) line { return line{Text: s, Style: styleDim()} }

func argMap(raw string) map[string]any {
	var m map[string]any
	_ = json.Unmarshal([]byte(raw), &m)
	return m
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// editChange extracts (path, old, new, isCreate) from the edit-family
// tools (edit / write / str_replace_editor).
func editChange(t *client.ToolCall) (path, oldText, newText string, create, ok bool) {
	m := argMap(t.Args)
	if m == nil {
		return "", "", "", false, false
	}
	path = str(m, "file_path", "path")
	switch t.Name {
	case "edit":
		return path, str(m, "old_string"), str(m, "new_string"), false, true
	case "write":
		return path, "", str(m, "content"), true, true
	case "str_replace_editor":
		switch str(m, "command") {
		case "str_replace":
			return path, str(m, "old_str"), str(m, "new_str"), false, true
		case "create":
			return path, "", str(m, "file_text"), true, true
		case "insert":
			return path, "", str(m, "new_str"), false, true
		}
	}
	return "", "", "", false, false
}

func isReadTool(t *client.ToolCall) bool {
	switch t.Name {
	case "read", "read_file":
		return true
	case "str_replace_editor":
		return str(argMap(t.Args), "command") == "view"
	}
	return false
}

// toolBodyLines renders the ⎿ body of one tool row.
func toolBodyLines(it *client.Item, expanded bool, rc *renderCtx) []line {
	t := it.Tool
	if t == nil {
		return nil
	}
	if lines := subagentLines(t, rc, expanded); lines != nil {
		return lines
	}
	if t.Status == client.ToolPending || t.Status == client.ToolRunning {
		return []line{dimLine("Running…")}
	}
	if t.Status == client.ToolFailed {
		return limitLines(splitStyled(firstNonEmpty(t.Output, "Error"), tui.NewStyle().Foreground(colErr)), expanded, collapsedLines)
	}
	if path, oldText, newText, create, ok := editChange(t); ok {
		if before, after, ok := fileChange(t); ok {
			return numberedEditLines(path, before, after, expanded)
		}
		return editLines(path, oldText, newText, create, expanded)
	}
	if isReadTool(t) {
		n := countLines(t.Output)
		if expanded {
			return splitStyled(t.Output, styleDim())
		}
		return []line{dimLine(fmt.Sprintf("Read %d lines", n))}
	}
	out := strings.Trim(strings.ReplaceAll(t.Output, "\r\n", "\n"), "\n")
	if out == "" {
		return []line{dimLine("(No content)")}
	}
	return limitLines(splitStyled(out, styleDim()), expanded, collapsedLines)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func countLines(s string) int {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func splitStyled(s string, st tui.Style) []line {
	s = strings.Trim(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	parts := strings.Split(s, "\n")
	out := make([]line, len(parts))
	for i, p := range parts {
		out[i] = line{Text: p, Style: st}
	}
	return out
}

// limitLines keeps the first n rows plus a "+N lines" marker unless
// expanded.
func limitLines(ls []line, expanded bool, n int) []line {
	if expanded || len(ls) <= n {
		return ls
	}
	out := append([]line(nil), ls[:n]...)
	return append(out, dimLine(fmt.Sprintf("… +%d lines (ctrl+o to expand)", len(ls)-n)))
}

// todoChecklist renders Claude Code's ☐/☒ list.
func todoChecklist(todos []client.Todo) []line {
	out := make([]line, 0, len(todos))
	for _, td := range todos {
		switch td.Status {
		case "completed":
			out = append(out, line{Text: "☒ " + td.Content, Style: styleDim().Strikethrough()})
		case "in_progress":
			out = append(out, line{Text: "☐ " + td.Content, Style: tui.NewStyle().Bold()})
		default:
			out = append(out, line{Text: "☐ " + td.Content})
		}
	}
	return out
}

// editLines renders an edit summary plus a line diff.
func editLines(path, oldText, newText string, create, expanded bool) []line {
	name := filepath.Base(path)
	if create {
		n := countLines(newText)
		out := []line{{Text: fmt.Sprintf("Wrote %s to %s", plural(n, "line"), name)}}
		body := make([]line, 0, n)
		hl := syntaxLines(path, newText)
		for i, l := range strings.Split(strings.TrimRight(newText, "\n"), "\n") {
			body = append(body, diffRow(0, 0, '+', l, pickLine(hl, i+1)))
		}
		return append(out, limitLines(body, expanded, collapsedDiffLines)...)
	}
	diff := lineDiff(oldText, newText)
	adds, dels := 0, 0
	for _, d := range diff {
		switch d.op {
		case '+':
			adds++
		case '-':
			dels++
		}
	}
	out := []line{{Text: fmt.Sprintf("Updated %s with %s and %s", name, plural(adds, "addition"), plural(dels, "removal"))}}
	body := make([]line, 0, len(diff))
	hlOld, hlNew := syntaxLines(path, oldText), syntaxLines(path, newText)
	oldNo, newNo := 0, 0
	for _, d := range diff {
		var spans []tui.TextSpan
		switch d.op {
		case '-':
			oldNo++
			spans = pickLine(hlOld, oldNo)
		case '+':
			newNo++
			spans = pickLine(hlNew, newNo)
		default:
			oldNo++
			newNo++
			spans = pickLine(hlNew, newNo)
		}
		body = append(body, diffRow(0, 0, d.op, d.text, spans))
	}
	return append(out, limitLines(body, expanded, collapsedDiffLines)...)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

type diffLine struct {
	op   byte // ' ', '+', '-'
	text string
}

// lineDiff is an LCS line diff (falls back to remove-all/add-all for
// very large inputs).
func lineDiff(oldText, newText string) []diffLine {
	a := splitKeep(oldText)
	b := splitKeep(newText)
	// Whole-file diffs share long unchanged runs: keep the common prefix
	// and suffix out of the LCS table.
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	out := make([]diffLine, 0, len(a)+len(b)-pre-suf)
	for _, l := range a[:pre] {
		out = append(out, diffLine{' ', l})
	}
	out = append(out, middleDiff(a[pre:len(a)-suf], b[pre:len(b)-suf])...)
	for _, l := range a[len(a)-suf:] {
		out = append(out, diffLine{' ', l})
	}
	return out
}

// middleDiff is the LCS diff of a and b (remove-all/add-all past a size
// bound).
func middleDiff(a, b []string) []diffLine {
	if len(a)*len(b) > 250000 {
		out := make([]diffLine, 0, len(a)+len(b))
		for _, l := range a {
			out = append(out, diffLine{'-', l})
		}
		for _, l := range b {
			out = append(out, diffLine{'+', l})
		}
		return out
	}
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	out := make([]diffLine, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			out = append(out, diffLine{' ', a[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, diffLine{'-', a[i]})
			i++
		default:
			out = append(out, diffLine{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, diffLine{'-', a[i]})
	}
	for ; j < m; j++ {
		out = append(out, diffLine{'+', b[j]})
	}
	return out
}

func splitKeep(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimRight(s, "\n"), "\n")
}

// approvalTitle names what is being approved (Claude Code wording).
func approvalTitle(tool string) string {
	switch tool {
	case "bash", "pwsh", "shell", "terminal_open", "terminal_send":
		return "Bash command"
	case "edit", "str_replace_editor":
		return "Edit file"
	case "write":
		return "Create file"
	case "web_fetch":
		return "Fetch"
	}
	return "Tool use"
}

// approvalBody previews the gated call from its transcript row.
func approvalBody(t *client.ToolCall) []line {
	if t == nil {
		return nil
	}
	if path, oldText, newText, create, ok := editChange(t); ok {
		head := []line{{Text: path, Style: tui.NewStyle().Bold()}}
		return append(head, editLines(path, oldText, newText, create, false)[1:]...)
	}
	m := argMap(t.Args)
	if cmd := str(m, "command"); cmd != "" {
		out := splitStyled(cmd, tui.NewStyle())
		if d := str(m, "description"); d != "" {
			out = append(out, dimLine(d))
		}
		return limitLines(out, false, 8)
	}
	return []line{{Text: toolTitle(t)}}
}

// subagentID reads the child session id a subagent call started.
func subagentID(t *client.ToolCall) string {
	var v struct {
		SubagentID string `json:"subagentId"`
	}
	if len(t.Value) > 0 && json.Unmarshal(t.Value, &v) == nil && v.SubagentID != "" {
		return v.SubagentID
	}
	if rest, ok := strings.CutPrefix(t.Output, "started subagent "); ok {
		return strings.TrimSpace(rest)
	}
	return ""
}

// subagentLines renders a subagent call as Claude Code's Task row: live
// progress from the monitored child, then "Done (N tool uses · time)".
// nil when the call is not a subagent (or its child is not monitored).
func subagentLines(t *client.ToolCall, rc *renderCtx, expanded bool) []line {
	if t.Name != "subagent" {
		return nil
	}
	child := rc.childConv(subagentID(t))
	if child == nil {
		return nil
	}
	uses, last, text := child.Stats()
	if child.Running || child.Cursor < 0 {
		out := []line{dimLine("Running… · " + plural(uses, "tool use"))}
		if last != nil {
			out = append(out, dimLine("⎿ "+toolTitle(last)))
		}
		return out
	}
	dur := ""
	if child.TurnStarted > 0 && child.TurnEnded >= child.TurnStarted {
		dur = " · " + elapsed(child.TurnEnded-child.TurnStarted)
	}
	out := []line{{Text: fmt.Sprintf("Done (%s%s)", plural(uses, "tool use"), dur)}}
	if expanded && text != "" {
		out = append(out, splitStyled(text, styleDim())...)
	}
	return out
}
