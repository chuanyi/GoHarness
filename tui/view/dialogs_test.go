package view

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

func newTestRoot(conv *client.Conversation, asks ...*client.Ask) *Root {
	st := client.NewStore(nil, ".")
	st.Conv = conv
	st.Asks = asks
	return NewRoot(st, Options{})
}

func TestApprovalDialogPreviewsTheCall(t *testing.T) {
	conv := client.NewConversation("s1")
	conv.Items = nil
	r := newTestRoot(conv, &client.Ask{EventID: "e1", AgentID: "s1", Kind: client.AskApproval,
		Approval: client.ApprovalRequest{ToolName: "bash", CallID: "c1", Reason: "runs a shell command"}})
	d, ok := r.currentDialog()
	if !ok {
		t.Fatal("no dialog")
	}
	out := plain(Dialog(d, 70), 70)
	mustContain(t, out, "Bash command", "runs a shell command", "Do you want to proceed?", "❯ 1. Yes", "2. No, and tell go-harness")
}

func TestQuestionDialogFlow(t *testing.T) {
	ask := &client.Ask{EventID: "e2", AgentID: "s1", Kind: client.AskQuestion, Questions: []client.Question{
		{ID: "q1", Header: "Color", Question: "Pick a color?", Options: []client.QuestionOption{{Label: "Red"}, {Label: "Blue", Description: "calm"}}},
		{ID: "q2", Question: "Which sizes?", MultiSelect: true, Options: []client.QuestionOption{{Label: "S"}, {Label: "M"}}},
	}}
	r := newTestRoot(client.NewConversation("s1"), ask)
	d, _ := r.currentDialog()
	mustContain(t, plain(Dialog(d, 70), 70), "[Color]", "☐ Q2", "Pick a color?", "❯ 1. Red", "2. Blue", "calm", "3. Type something.")

	r.questionKey(ask, keyRune('2')) // single-select answers immediately
	if r.ask.q != 1 || len(r.ask.answers) != 1 || r.ask.answers[0].Selected[0] != "Blue" {
		t.Fatalf("after q1: %+v", r.ask)
	}
	d, _ = r.currentDialog()
	mustContain(t, plain(Dialog(d, 70), 70), "☒ Color", "Which sizes?", "[ ] S", "Submit")
	r.questionKey(ask, keyRune(' ')) // toggle S
	if !r.ask.checked[0] {
		t.Fatal("space did not toggle")
	}
	d, _ = r.currentDialog()
	mustContain(t, plain(Dialog(d, 70), 70), "[x] S")
}

// A plan longer than the screen scrolls inside its frame while the
// choices stay on screen (Claude Code's exit-plan prompt).
func TestLongPlanDialogScrollsAboveTheChoices(t *testing.T) {
	var plan strings.Builder
	plan.WriteString("# The plan\n\n")
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&plan, "%d. step number %d\n", i, i)
	}
	ask := &client.Ask{EventID: "e3", AgentID: "s1", Kind: client.AskQuestion, Questions: []client.Question{{
		ID: "q1", Question: "Approve?", Detail: plan.String(), Intent: &client.QuestionIntent{Kind: "plan-review"},
		Options: []client.QuestionOption{{Label: "Yes, and auto-accept edits"}, {Label: "No, keep planning"}},
	}}}
	r := newTestRoot(client.NewConversation("s1"), ask)
	const width, height = 100, 30 // Root's size without an App

	screen := func() string {
		t.Helper()
		d, ok := r.dialogOnScreen()
		if !ok {
			t.Fatal("no dialog")
		}
		onScreen(t, Dialog(d, width).Root, width, height, r.chromeRows())
		out := strings.TrimRight(plain(Dialog(d, width), width), "\n")
		if n := strings.Count(out, "\n") + 1 + r.chromeRows(); n > height {
			t.Fatalf("dialog takes %d rows of %d:\n%s", n, height, out)
		}
		return out
	}
	out := screen()
	mustContain(t, out, "Ready to code?", "Here is go-harness's plan:", "The plan", "1. step number 1",
		"↓", "more lines", "Would you like to proceed?", "❯ 1. Yes, and auto-accept edits", "2. No, keep planning", "╭")
	if strings.Contains(out, "step number 80") || strings.Contains(out, "# The plan") {
		t.Fatalf("plan not clipped or not rendered as markdown:\n%s", out)
	}

	if !r.handleAskKey(tui.KeyEvent{Key: tui.KeyPageDown}) || r.dlg.scroll == 0 {
		t.Fatalf("pgdn did not scroll: %+v", r.dlg)
	}
	mustContain(t, screen(), "↑", "❯ 1. Yes")
	r.handleAskKey(tui.KeyEvent{Key: tui.KeyEnd})
	out = screen()
	mustContain(t, out, "80. step number 80", "❯ 1. Yes")
	if strings.Contains(out, "step number 1 ") || regexp.MustCompile(`↓ \d+ more lines`).MatchString(out) {
		t.Fatalf("end did not reach the bottom:\n%s", out)
	}
	// ↑/↓ still move between the choices.
	r.handleAskKey(tui.KeyEvent{Key: tui.KeyDown})
	mustContain(t, screen(), "❯ 2. No, keep planning")
}

// A short plan keeps its natural height (no scroll hint).
func TestShortPlanDialogFits(t *testing.T) {
	ask := &client.Ask{EventID: "e4", AgentID: "s1", Kind: client.AskQuestion, Questions: []client.Question{{
		ID: "q1", Question: "Approve?", Detail: "Just **one** step.", Intent: &client.QuestionIntent{Kind: "plan-review"},
		Options: []client.QuestionOption{{Label: "Yes"}},
	}}}
	r := newTestRoot(client.NewConversation("s1"), ask)
	d, _ := r.dialogOnScreen()
	out := plain(Dialog(d, 80), 80)
	mustContain(t, out, "Just one step.", "❯ 1. Yes")
	if strings.Contains(out, "more lines") || r.dlg.max != 0 {
		t.Fatalf("short plan scrolls:\n%s", out)
	}
}

// onScreen lays dlg out the way Root.Render does (a growing transcript
// above, chrome rows below) and fails when the transcript squeezes it.
func onScreen(t *testing.T, dlg *tui.Element, width, height, chrome int) {
	t.Helper()
	root := tui.New(tui.WithDirection(tui.Column), tui.WithWidth(width), tui.WithHeight(height))
	transcript := tui.New(tui.WithDirection(tui.Column), tui.WithScrollable(tui.ScrollVertical), tui.WithFlexGrow(1))
	for i := range 60 {
		transcript.AddChild(tui.New(tui.WithText(fmt.Sprintf("row %d", i)), tui.WithFlexShrink(0)))
	}
	want := measure(dlg, width)
	root.AddChild(transcript, dlg, tui.New(tui.WithFlexShrink(0), tui.WithHeight(chrome)))
	root.Render(tui.NewBuffer(width, height), width, height)
	if got := dlg.Rect(); got.Height != want || got.Y+got.Height > height-chrome {
		t.Fatalf("dialog laid out at %+v (needs %d rows, screen %d, chrome %d)", got, want, height, chrome)
	}
}
