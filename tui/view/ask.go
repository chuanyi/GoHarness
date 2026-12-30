package view

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// choice is one selectable dialog row.
type choice struct {
	Label   string
	Desc    string
	Cursor  bool
	Checked bool
	Multi   bool // render a [ ]/[x] box
	Number  int  // 0 = unnumbered
}

// dialog is the render model of the panel that replaces the composer
// while an approval / ask_user waterfall is pending.
type dialog struct {
	Key     string // identity of the pending ask (body scroll resets on change)
	Title   string
	Tabs    string
	Intro   string // line above the body
	Body    []line
	Prompt  string
	Choices []choice
	Typing  bool
	Custom  string
	Footer  string
	// Markdown, when set, is the body as markdown (Body is ignored);
	// Framed draws the body in its own box (Claude Code's plan prompt).
	Markdown string
	Framed   bool

	body dialogBody // sized by fitBody
}

// askState is the in-progress interaction with the current ask.
type askState struct {
	shownPreset presetScope
	eventID     string
	sel         int
	q           int
	checked     map[int]bool
	answers     []client.QuestionAnswer
	typing      bool
	custom      []rune
}

func (r *Root) askSync() *client.Ask {
	a := r.store.CurrentAsk()
	if a == nil {
		r.ask = askState{}
		return nil
	}
	if r.ask.eventID != a.EventID {
		r.ask = askState{eventID: a.EventID, checked: map[int]bool{}}
	}
	return a
}

// currentDialog builds the dialog for the pending ask (ok=false: none).
func (r *Root) currentDialog() (dialog, bool) {
	if r.connection != nil {
		return r.connection.dialog(r.width()), true
	}
	a := r.askSync()
	if a == nil {
		if r.picker != nil {
			return r.picker.dialog(), true
		}
		return dialog{}, false
	}
	if a.Kind == client.AskApproval {
		return r.approvalDialog(a), true
	}
	return r.questionDialog(a), true
}

func (r *Root) agentNote(a *client.Ask) string {
	if r.store.Conv != nil && a.AgentID != "" && a.AgentID != r.store.Conv.ID {
		return " (subagent " + a.AgentID + ")"
	}
	return ""
}

// A call ID can recur in history or another conversation. Only the
// pending request identifies the persistent change presented to the user.
type presetScope struct{ event, agent, call, target string }

func requestedPreset(a *client.Ask) presetScope {
	raw := a.Approval.Arguments
	if a.EventID == "" || strings.TrimSpace(a.AgentID) == "" || a.Approval.CallID == "" || !json.Valid(raw) {
		return presetScope{}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, _ := d.Token()
	key, _ := d.Token()
	var target string
	if start != json.Delim('{') || key != "preset" || d.Decode(&target) != nil || d.More() {
		return presetScope{}
	}
	switch target {
	case "read-only", "workspace-write", "danger-full-access":
		return presetScope{a.EventID, a.AgentID, a.Approval.CallID, target}
	}
	return presetScope{}
}

func (r *Root) approvalDialog(a *client.Ask) dialog {
	if a.Approval.ToolName == "permission_preset" {
		scope := requestedPreset(a)
		r.ask.shownPreset = scope
		d := dialog{Key: a.EventID, Title: "Permission change · Agent " + a.AgentID}
		if scope.target == "" {
			d.Prompt = "Invalid permission request. Approval disabled."
			d.Footer = "esc reject"
			return d
		}
		d.Body = []line{{Text: "Session preset: " + scope.target}, {Text: "This change persists after restart."}}
		d.Prompt = "Apply " + scope.target + "?"
		d.Footer = "↑/↓ select · enter confirm · esc reject"
		d.Choices = []choice{{Label: "Yes", Number: 1, Cursor: r.ask.sel == 0}, {Label: "No", Number: 2, Cursor: r.ask.sel == 1}}
		return d
	}

	var tool *client.ToolCall
	if r.store.Conv != nil {
		if it := r.store.Conv.ToolByCall(a.Approval.CallID); it != nil {
			tool = it.Tool
		}
	}
	d := dialog{
		Key:    a.EventID,
		Title:  approvalTitle(a.Approval.ToolName) + r.agentNote(a),
		Body:   approvalBody(tool),
		Prompt: "Do you want to proceed?",
		Footer: "↑/↓ select · enter confirm · esc reject",
	}
	if len(d.Body) == 0 {
		d.Body = []line{{Text: a.Approval.ToolName}}
	}
	if reason := approvalReason(a.Approval); reason != "" {
		d.Body = append(d.Body, dimLine(reason))
	}
	labels := []string{"Yes", "No, and tell go-harness what to do differently (esc)"}
	for i, l := range labels {
		d.Choices = append(d.Choices, choice{Label: l, Number: i + 1, Cursor: r.ask.sel == i})
	}
	return d
}

func approvalReason(req client.ApprovalRequest) string {
	for _, k := range []string{"zh", "en"} {
		if v := req.DisplayReason[k]; v != "" {
			return v
		}
	}
	return req.Reason
}

func (r *Root) questionDialog(a *client.Ask) dialog {
	if len(a.Questions) == 0 {
		return dialog{Title: "Question", Footer: "esc dismiss"}
	}
	q := a.Questions[r.ask.q]
	d := dialog{
		Key:    fmt.Sprintf("%s#%d", a.EventID, r.ask.q),
		Title:  firstNonEmpty(q.Header, "Question") + r.agentNote(a),
		Prompt: q.Question,
		Typing: r.ask.typing,
		Custom: string(r.ask.custom),
	}
	if q.Detail != "" {
		d.Body = splitStyled(q.Detail, styleDim())
	}
	if q.Intent != nil && q.Intent.Kind == "plan-review" {
		// Claude Code's exit-plan prompt: the plan reads as content, not
		// as a dim footnote.
		d.Title = "Ready to code?" + r.agentNote(a)
		d.Intro = "Here is go-harness's plan:"
		d.Prompt = "Would you like to proceed?"
		d.Body, d.Markdown, d.Framed = nil, q.Detail, true
	}
	if len(a.Questions) > 1 {
		var tabs []string
		for i, qq := range a.Questions {
			mark := "☐"
			if i < r.ask.q {
				mark = "☒"
			}
			label := firstNonEmpty(qq.Header, fmt.Sprintf("Q%d", i+1))
			if i == r.ask.q {
				label = "[" + label + "]"
			}
			tabs = append(tabs, mark+" "+label)
		}
		d.Tabs = strings.Join(tabs, "  ")
	}
	rows := r.questionRows(q)
	for i, row := range rows {
		row.Cursor = r.ask.sel == i
		d.Choices = append(d.Choices, row)
	}
	switch {
	case r.ask.typing:
		d.Footer = "type your answer · enter confirm · esc back"
	case q.MultiSelect:
		d.Footer = "space toggle · ↑/↓ navigate · enter on Submit · esc dismiss"
	default:
		d.Footer = "enter select · ↑/↓ navigate · esc dismiss"
	}
	return d
}

// questionRows: the options, "Type something.", and (multi-select) a
// final Submit row.
func (r *Root) questionRows(q client.Question) []choice {
	rows := make([]choice, 0, len(q.Options)+2)
	for i, o := range q.Options {
		rows = append(rows, choice{Label: o.Label, Desc: o.Description, Number: i + 1, Multi: q.MultiSelect, Checked: r.ask.checked[i]})
	}
	rows = append(rows, choice{Label: "Type something.", Number: len(q.Options) + 1})
	if q.MultiSelect {
		rows = append(rows, choice{Label: "Submit"})
	}
	return rows
}

// handleAskKey drives the pending dialog. Returns true when an ask is
// active (every key belongs to the dialog then).
func (r *Root) handleAskKey(ke tui.KeyEvent) bool {
	a := r.askSync()
	if a == nil {
		return false
	}
	if r.dialogScrollKey(ke) {
		return true
	}
	if a.Kind == client.AskApproval {
		r.approvalKey(a, ke)
	} else {
		r.questionKey(a, ke)
	}
	return true
}

func (r *Root) approvalKey(a *client.Ask, ke tui.KeyEvent) {
	answer := func(outcome string) {
		if outcome == client.ApprovalAllow && a.Approval.ToolName == "permission_preset" {
			if scope := requestedPreset(a); scope.target == "" || scope != r.ask.shownPreset {
				return
			}
		}
		r.store.AnswerApproval(a, outcome)
		r.ask = askState{}
	}
	switch {
	case ke.Key == tui.KeyUp, ke.Key == tui.KeyDown, ke.Key == tui.KeyTab:
		r.ask.sel = 1 - r.ask.sel
	case ke.Key == tui.KeyRune && (ke.Rune == '1' || ke.Rune == 'y'):
		answer(client.ApprovalAllow)
	case ke.Key == tui.KeyRune && (ke.Rune == '2' || ke.Rune == 'n'):
		answer(client.ApprovalReject)
	case ke.Key == tui.KeyEnter:
		if r.ask.sel == 0 {
			answer(client.ApprovalAllow)
		} else {
			answer(client.ApprovalReject)
		}
	case ke.Key == tui.KeyEscape:
		answer(client.ApprovalReject)
	}
}

func (r *Root) questionKey(a *client.Ask, ke tui.KeyEvent) {
	if len(a.Questions) == 0 {
		if ke.Key == tui.KeyEscape || ke.Key == tui.KeyEnter {
			r.store.DismissQuestions(a)
			r.ask = askState{}
		}
		return
	}
	q := a.Questions[r.ask.q]
	rows := r.questionRows(q)
	otherRow := len(q.Options)
	if r.ask.typing {
		switch {
		case ke.Key == tui.KeyEscape:
			r.ask.typing = false
		case ke.Key == tui.KeyEnter:
			if text := strings.TrimSpace(string(r.ask.custom)); text != "" {
				r.recordAnswer(a, client.QuestionAnswer{ID: q.ID, Selected: r.checkedLabels(q), Custom: text})
			}
		case ke.Key == tui.KeyBackspace:
			if n := len(r.ask.custom); n > 0 {
				r.ask.custom = r.ask.custom[:n-1]
			}
		case ke.Key == tui.KeyRune && ke.Mod&(tui.ModCtrl|tui.ModAlt) == 0:
			r.ask.custom = append(r.ask.custom, ke.Rune)
		}
		return
	}
	switch {
	case ke.Key == tui.KeyEscape:
		r.store.DismissQuestions(a)
		r.ask = askState{}
	case ke.Key == tui.KeyUp:
		r.ask.sel = (r.ask.sel - 1 + len(rows)) % len(rows)
	case ke.Key == tui.KeyDown, ke.Key == tui.KeyTab:
		r.ask.sel = (r.ask.sel + 1) % len(rows)
	case ke.Key == tui.KeyRune && ke.Rune >= '1' && ke.Rune <= '9':
		if i := int(ke.Rune - '1'); i < len(rows) && rows[i].Number != 0 {
			r.ask.sel = i
			r.activateRow(a, q, i, otherRow)
		}
	case ke.Key == tui.KeyRune && ke.Rune == ' ' && q.MultiSelect && r.ask.sel < otherRow:
		r.ask.checked[r.ask.sel] = !r.ask.checked[r.ask.sel]
	case ke.Key == tui.KeyEnter:
		r.activateRow(a, q, r.ask.sel, otherRow)
	}
}

func (r *Root) activateRow(a *client.Ask, q client.Question, i, otherRow int) {
	switch {
	case i == otherRow:
		r.ask.typing = true
	case i > otherRow: // Submit (multi-select)
		r.recordAnswer(a, client.QuestionAnswer{ID: q.ID, Selected: r.checkedLabels(q)})
	case q.MultiSelect:
		r.ask.checked[i] = !r.ask.checked[i]
	default:
		r.recordAnswer(a, client.QuestionAnswer{ID: q.ID, Selected: []string{q.Options[i].Label}})
	}
}

func (r *Root) checkedLabels(q client.Question) []string {
	out := []string{}
	for i, o := range q.Options {
		if r.ask.checked[i] {
			out = append(out, o.Label)
		}
	}
	return out
}

// recordAnswer stores one answer and advances; the last one submits.
func (r *Root) recordAnswer(a *client.Ask, ans client.QuestionAnswer) {
	r.ask.answers = append(r.ask.answers, ans)
	r.ask.q++
	r.ask.sel = 0
	r.ask.checked = map[int]bool{}
	r.ask.typing = false
	r.ask.custom = nil
	if r.ask.q >= len(a.Questions) {
		r.store.AnswerQuestions(a, r.ask.answers)
		r.ask = askState{}
	}
}

// choiceMarker is the cursor cell (rendered in its own 2-cell column:
// leading spaces in a text span are trimmed).
func choiceMarker(c choice) string {
	if c.Cursor {
		return "❯"
	}
	return ""
}

func choiceText(c choice) string {
	var b strings.Builder
	if c.Number > 0 {
		fmt.Fprintf(&b, "%d. ", c.Number)
	}
	if c.Multi {
		if c.Checked {
			b.WriteString("[x] ")
		} else {
			b.WriteString("[ ] ")
		}
	}
	b.WriteString(c.Label)
	return b.String()
}

func choiceStyle(c choice) tui.Style {
	if c.Cursor {
		return styleAccent()
	}
	return tui.NewStyle()
}
