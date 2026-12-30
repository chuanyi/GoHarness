package systemprompt

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// systemMessageEventData is the canonical wire-shape {turn, step,
// message} map the loop emits for system/message. Mirrors loop.go:1038.
func systemMessageEventData(text string) map[string]any {
	return map[string]any{
		"turn": 1,
		"step": 1,
		"message": llm.Message{
			ID:      "sys-1",
			Role:    llm.RoleSystem,
			Content: []llm.ContentBlock{llm.NewTextBlock(text)},
			Source:  llm.Source{Kind: llm.SourcePlugin, Plugin: "@deepseek-ai/dsh-system-prompt"},
		},
	}
}

func newTestSession(t *testing.T) *session.Session {
	t.Helper()
	store := session.NewStore(cordis.New())
	return store.Prepare("sess_test", session.PrepareOptions{Cwd: "C:\\work"})
}

// TestProjectFirstRenderAppendsHead covers the no-head branch: the very
// first prompt reserves surface node 0 with an append.
func TestProjectFirstRenderAppendsHead(t *testing.T) {
	sess := newTestSession(t)
	p := NewSystemPromptProjection()

	commits := p.Project(sess, "hello world", SystemPromptDecisionInput{})
	if got, want := len(commits), 1; got != want {
		t.Fatalf("first render must produce one commit, got %d", got)
	}
	c := commits[0]
	if !c.SurfaceOp.Append {
		t.Fatalf("first render must be an append, got %+v", c.SurfaceOp)
	}
	if len(c.Sources) != 0 {
		t.Fatalf("append must not carry sourceEventSeqs, got %v", c.Sources)
	}
	if c.Message.Role != llm.RoleSystem {
		t.Fatalf("first commit must be a system message, got role=%q", c.Message.Role)
	}
	if got := messageText(c.Message); got != "hello world" {
		t.Fatalf("first commit text: got %q want %q", got, "hello world")
	}
	if c.Message.Source.Kind != llm.SourceSystemPrompt || c.Message.Source.Plugin != "" {
		t.Fatalf("source = %+v, want the V4 {kind: system-prompt}", c.Message.Source)
	}
}

// TestProjectIdenticalHeadIsNoop covers the dedup branch: when the head
// already carries the rendered text, the projection must not write a new
// event (this is the root cause of the plan-mode system-prompt thrash).
func TestProjectIdenticalHeadIsNoop(t *testing.T) {
	sess := newTestSession(t)
	p := NewSystemPromptProjection()

	// First render seeds the head.
	first := p.Project(sess, "Plan on.\n<plan:policy>\n...\n</plan:policy>", SystemPromptDecisionInput{})
	if _, err := sess.AppendSurface("system/message", systemMessageEventData("Plan on.\n<plan:policy>\n...\n</plan:policy>"), first[0].SurfaceOp, first[0].Sources); err != nil {
		t.Fatalf("first append: %v", err)
	}

	// Identical text must dedup — no commit returned.
	commits := p.Project(sess, "Plan on.\n<plan:policy>\n...\n</plan:policy>", SystemPromptDecisionInput{})
	if len(commits) != 0 {
		t.Fatalf("identical render must dedup, got %d commits", len(commits))
	}

	// Cross-check: session.Events() grew by exactly one.
	if got := len(sess.Events()); got != 1 {
		t.Fatalf("session must carry exactly the head node, got %d events", got)
	}
	if got := len(sess.SurfaceNodes()); got != 1 {
		t.Fatalf("surface must hold one node, got %d", got)
	}
}

// TestProjectChangedHeadReplaces covers the in-place replace branch: a
// changed render replaces the head (this is the plan-mode "policy
// disappeared" case after Bug A makes the section text go away).
func TestProjectChangedHeadReplaces(t *testing.T) {
	sess := newTestSession(t)
	p := NewSystemPromptProjection()

	first := p.Project(sess, "<plan:policy>\nold\n</plan:policy>", SystemPromptDecisionInput{})
	if _, err := sess.AppendSurface("system/message", systemMessageEventData("<plan:policy>\nold\n</plan:policy>"), first[0].SurfaceOp, first[0].Sources); err != nil {
		t.Fatalf("first append: %v", err)
	}
	headSeq := sess.SurfaceNodes()[0]

	commits := p.Project(sess, "no plan policy now", SystemPromptDecisionInput{})
	if got, want := len(commits), 1; got != want {
		t.Fatalf("changed render must produce one commit, got %d", got)
	}
	c := commits[0]
	if !c.SurfaceOp.Replace {
		t.Fatalf("changed render must replace, got %+v", c.SurfaceOp)
	}
	if c.SurfaceOp.Start != headSeq || c.SurfaceOp.End != headSeq {
		t.Fatalf("replace must target headSeq %d, got [%d,%d]", headSeq, c.SurfaceOp.Start, c.SurfaceOp.End)
	}
	if len(c.Sources) != 1 || c.Sources[0] != headSeq {
		t.Fatalf("replace must carry sources=[headSeq %d], got %v", headSeq, c.Sources)
	}
	if got := messageText(c.Message); got != "no plan policy now" {
		t.Fatalf("replace content text mismatch: got %q", got)
	}

	// Commit and verify the surface fold actually replaces — no
	// accumulation of stale system nodes.
	if _, err := sess.AppendSurface("system/message", systemMessageEventData("no plan policy now"), c.SurfaceOp, c.Sources); err != nil {
		t.Fatalf("replace append: %v", err)
	}
	nodes := sess.SurfaceNodes()
	if got := len(nodes); got != 1 {
		t.Fatalf("after replace, surface must still hold one node, got %d", got)
	}
	if nodes[0] == headSeq {
		t.Fatalf("after replace, surface node seq must change, still %d", headSeq)
	}
}

// TestProjectEmptyRenderReplacesHead covers the empty-render case
// (rendered == ""): dsh invariant is the first prompt reserves head 0
// even when empty, and later renders replace it. This is the case
// after a plan-mode exit that strips every dynamic section.
func TestProjectEmptyRenderReplacesHead(t *testing.T) {
	sess := newTestSession(t)
	p := NewSystemPromptProjection()

	first := p.Project(sess, "initial", SystemPromptDecisionInput{})
	if _, err := sess.AppendSurface("system/message", systemMessageEventData("initial"), first[0].SurfaceOp, first[0].Sources); err != nil {
		t.Fatalf("first append: %v", err)
	}

	commits := p.Project(sess, "", SystemPromptDecisionInput{})
	if got, want := len(commits), 1; got != want {
		t.Fatalf("empty render after head must replace, got %d commits", got)
	}
	if !commits[0].SurfaceOp.Replace {
		t.Fatalf("empty render must replace head, got %+v", commits[0].SurfaceOp)
	}
	if got := messageText(commits[0].Message); got != "" {
		t.Fatalf("replace content must be empty, got %q", got)
	}
}

// messageText is a tiny helper that returns the first text block of an
// llm.Message — mirrors dsh runtime-context.ts `textOf`.
func messageText(m llm.Message) string {
	for _, b := range m.Content {
		if b.Type == "text" {
			return b.Text
		}
	}
	return ""
}
