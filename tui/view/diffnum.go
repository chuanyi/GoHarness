package view

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// diffContext is the unchanged lines kept around each change.
const diffContext = 3

// fileChange reads the whole-file before/after an edit or write returned
// as its value (ok=false: no such value, e.g. still running). before is
// nil when the write created the file.
func fileChange(t *client.ToolCall) (before *string, after string, ok bool) {
	var v struct {
		Before *string `json:"before"`
		After  *string `json:"after"`
	}
	if len(t.Value) == 0 || json.Unmarshal(t.Value, &v) != nil || v.After == nil {
		return nil, "", false
	}
	return v.Before, *v.After, true
}

// numberedEditLines renders a finished edit Claude Code style: a summary,
// then each change with file line numbers (old numbers on removals, new
// ones elsewhere) and diffContext lines around it; hunks are separated
// by "...".
func numberedEditLines(path string, before *string, after string, expanded bool) []line {
	name := filepath.Base(path)
	if before == nil {
		b := splitKeep(after)
		out := []line{{Text: fmt.Sprintf("Wrote %s to %s", plural(len(b), "line"), name)}}
		w := len(fmt.Sprint(len(b)))
		hl := syntaxLines(path, after)
		body := make([]line, 0, len(b))
		for i, l := range b {
			body = append(body, diffRow(w, i+1, '+', l, pickLine(hl, i+1)))
		}
		return append(out, limitLines(body, expanded, collapsedDiffLines)...)
	}

	diff := lineDiff(*before, after)
	nums := make([]int, len(diff))
	keep := make([]bool, len(diff))
	adds, dels, oldNo, newNo := 0, 0, 0, 0
	for i, d := range diff {
		switch d.op {
		case '-':
			dels++
			oldNo++
			nums[i] = oldNo
		case '+':
			adds++
			newNo++
			nums[i] = newNo
		default:
			oldNo++
			newNo++
			nums[i] = newNo
		}
		if d.op != ' ' {
			for j := max(0, i-diffContext); j <= min(len(diff)-1, i+diffContext); j++ {
				keep[j] = true
			}
		}
	}
	out := []line{{Text: fmt.Sprintf("Updated %s with %s and %s", name, plural(adds, "addition"), plural(dels, "removal"))}}
	w := 1
	for i, n := range nums {
		if keep[i] {
			w = max(w, len(fmt.Sprint(n)))
		}
	}
	hlOld, hlNew := syntaxLines(path, *before), syntaxLines(path, after)
	body := []line{}
	gap := false
	for i, d := range diff {
		if !keep[i] {
			gap = true
			continue
		}
		if gap && len(body) > 0 {
			body = append(body, dimLine(strings.Repeat(" ", w-1)+"..."))
		}
		gap = false
		hl := hlNew
		if d.op == '-' {
			hl = hlOld
		}
		body = append(body, diffRow(w, nums[i], d.op, d.text, pickLine(hl, nums[i])))
	}
	return append(out, limitLines(body, expanded, collapsedDiffLines)...)
}

// diffRow is one diff line, numbered when w > 0 (`  95 + text`; tabs
// indent two cells, like Claude Code), syntax-colored by spans when set.
func diffRow(w, no int, op byte, text string, spans []tui.TextSpan) line {
	text = strings.ReplaceAll(text, "\t", "  ")
	body := strings.TrimLeft(text, " ")
	ln := line{Text: body, Num: no, NumW: w, Sign: op, Indent: len(text) - len(body), Style: tui.NewStyle()}
	var bg *tui.Color
	switch op {
	case '+':
		ln.Style, ln.Fill, bg = styleAdded, true, &colAddedBg
	case '-':
		ln.Style, ln.Fill, bg = styleRemoved, true, &colRemovedBg
	}
	if spans != nil {
		ln.Spans, ln.Indent = codeSpans(spans, bg)
	}
	return ln
}

// pickLine is line no (1-based) of highlighted lines (nil: none).
func pickLine(hl [][]tui.TextSpan, no int) []tui.TextSpan {
	if no < 1 || no > len(hl) {
		return nil
	}
	return hl[no-1]
}

// lineElement renders one body row (diff rows as number / sign / text
// columns).
func lineElement(ln line) *tui.Element {
	if ln.Sign == 0 {
		opts := []tui.Option{tui.WithText(ln.Text), tui.WithFlexShrink(0), tui.WithTextStyle(ln.Style)}
		if ln.Fill {
			opts = append(opts, tui.WithBackground(ln.Style))
		}
		return tui.New(opts...)
	}
	opts := []tui.Option{tui.WithDisplay(tui.DisplayFlex), tui.WithDirection(tui.Row), tui.WithFlexShrink(0)}
	if ln.Fill {
		opts = append(opts, tui.WithBackground(ln.Style))
	}
	row := tui.New(opts...)
	gutter := ln.Style
	if !ln.Fill {
		gutter = styleDim()
	}
	if ln.NumW > 0 {
		row.AddChild(tui.New(tui.WithText(fmt.Sprint(ln.Num)), tui.WithWidth(ln.NumW), tui.WithFlexShrink(0), tui.WithTextAlign(tui.TextAlignRight), tui.WithTextStyle(gutter)))
	}
	row.AddChild(tui.New(tui.WithText(string(ln.Sign)), tui.WithWidth(3), tui.WithFlexShrink(0), tui.WithTextAlign(tui.TextAlignCenter), tui.WithTextStyle(ln.Style)))
	if ln.Indent > 0 {
		row.AddChild(tui.New(tui.WithWidth(ln.Indent), tui.WithFlexShrink(0)))
	}
	text := tui.WithText(ln.Text)
	if ln.Spans != nil {
		text = tui.WithRichText(ln.Spans...)
	}
	row.AddChild(tui.New(text, tui.WithFlexGrow(1), tui.WithMinWidth(0), tui.WithTextStyle(ln.Style)))
	return row
}
