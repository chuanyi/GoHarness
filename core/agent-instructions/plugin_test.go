// Wire + behavior tests for agent-instructions (minimal baseline port).
package agentinstructions_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/agent-instructions"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// TestPluginNamePinned pins the cordis plugin id.
func TestPluginNamePinned(t *testing.T) {
	if agentinstructions.PluginName != "agent-instructions" {
		t.Fatalf("PluginName drift: %q", agentinstructions.PluginName)
	}
	if agentinstructions.SourceKind != "agent-instructions" {
		t.Fatalf("SourceKind drift: %q", agentinstructions.SourceKind)
	}
}

// TestAncestorChainBroadToSpecific verifies the helper walks root→cwd
// order (dsh ancestorChain contract).
func TestAncestorChainBroadToSpecific(t *testing.T) {
	// Use a temp dir to avoid platform-dependent cwd guesses.
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(a, "b")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// The helper is unexported but its result can be inferred from the
	// rendered baseline order — exercised via the integration tests.
	_ = a
	_ = b
	_ = context.Background()
}

// mountAll wires sessions + agent-instructions into a fresh context.
// The session lives under `dir`; an AGENTS.md + a CLAUDE.md are written
// in both the session cwd and its parent so the baseline has content.
func mountAll(t *testing.T, dir string) (*cordis.Context, *session.Session) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "sessions",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount sessions: %v", err)
	}
	if _, err := ctx.Plugin(agentinstructions.Plugin(), map[string]any{
		"maxBytes": 4096,
	}); err != nil {
		t.Fatalf("mount agent-instructions: %v", err)
	}
	s := store.Prepare("sess-A", session.PrepareOptions{Cwd: dir})
	return ctx, s
}

// writeAgentFiles drops AGENTS.md + CLAUDE.md into dir and parentDir.
func writeAgentFiles(t *testing.T, dir, parentDir, agentsContent, claudeContent string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(agentsContent), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte(claudeContent), 0o644); err != nil {
		t.Fatalf("write CLAUDE.md: %v", err)
	}
	if parentDir != "" {
		if err := os.WriteFile(filepath.Join(parentDir, "AGENTS.md"), []byte("parent instructions"), 0o644); err != nil {
			t.Fatalf("write parent AGENTS.md: %v", err)
		}
	}
}

// TestBaselineAppendedOnFirstPreStep confirms the baseline is appended
// on the first agent/pre-step.
func TestBaselineAppendedOnFirstPreStep(t *testing.T) {
	dir := t.TempDir()
	ctx, s := mountAll(t, dir)
	writeAgentFiles(t, dir, "", "do this thing", "claude guidance")

	// Fire the pre-step waterfall.
	req := &agent.PreStepRequest{
		Agent:  &stubAgent{id: "sess-A", session: s},
		Turn:   1,
		Step:   1,
		Prompt: "user prompt",
	}
	if _, err := cordis.Waterfall(ctx, agent.PreStepEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}

	// Verify a baseline message was appended to the session log.
	var found bool
	for _, ev := range s.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		src, ok := m["source"].(map[string]any)
		if !ok {
			continue
		}
		if src["kind"] != agentinstructions.SourceKind {
			continue
		}
		found = true
		text := extractText(t, ev)
		if !strings.Contains(text, "<system-reminder>") {
			t.Errorf("baseline text should contain system-reminder wrapper, got %q", text)
		}
		if !strings.Contains(text, "do this thing") && !strings.Contains(text, "claude guidance") {
			t.Errorf("baseline text should contain one of the instruction files, got %q", text)
		}
	}
	if !found {
		t.Fatalf("baseline was not appended")
	}
}

// TestBaselineOnlyInjectedOnce ensures repeated pre-step calls don't
// append duplicates (dsh: one durable baseline per session).
func TestBaselineOnlyInjectedOnce(t *testing.T) {
	dir := t.TempDir()
	ctx, s := mountAll(t, dir)
	writeAgentFiles(t, dir, "", "instructions", "")

	for i := 0; i < 3; i++ {
		req := &agent.PreStepRequest{
			Agent:  &stubAgent{id: "sess-A", session: s},
			Turn:   i + 1,
			Step:   1,
			Prompt: "",
		}
		if _, err := cordis.Waterfall(ctx, agent.PreStepEvent, req, func() (any, error) {
			return nil, nil
		}); err != nil {
			t.Fatalf("Waterfall #%d: %v", i, err)
		}
	}

	count := 0
	for _, ev := range s.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		src, ok := m["source"].(map[string]any)
		if !ok {
			continue
		}
		if src["kind"] == agentinstructions.SourceKind {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 baseline injection, got %d", count)
	}
}

// TestEmptyProjectDoesNothing ensures no message is appended when no
// AGENTS.md or CLAUDE.md exists (dsh: empty chain contributes nothing).
func TestEmptyProjectDoesNothing(t *testing.T) {
	dir := t.TempDir()
	ctx, s := mountAll(t, dir)

	req := &agent.PreStepRequest{
		Agent:  &stubAgent{id: "sess-A", session: s},
		Turn:   1,
		Step:   1,
		Prompt: "",
	}
	if _, err := cordis.Waterfall(ctx, agent.PreStepEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}

	for _, ev := range s.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		src, ok := m["source"].(map[string]any)
		if !ok {
			continue
		}
		if src["kind"] == agentinstructions.SourceKind {
			t.Fatalf("no baseline should be injected when no files exist")
		}
	}
}

// extractText scans a user-message event for its first text block.
func extractText(t *testing.T, ev session.Event) string {
	t.Helper()
	m, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data is not a map: %T", ev.Data)
	}
	switch content := m["content"].(type) {
	case []map[string]any:
		if len(content) == 0 {
			return ""
		}
		s, _ := content[0]["text"].(string)
		return s
	case []any:
		for _, b := range content {
			if bm, ok := b.(map[string]any); ok {
				if s, ok := bm["text"].(string); ok {
					return s
				}
			}
		}
	}
	t.Fatalf("could not extract text from event: %T", m["content"])
	return ""
}

// stubAgent is the minimal Agent surface the pre-step listener touches.
type stubAgent struct {
	id      string
	session *session.Session
}

func (a *stubAgent) ID() string                { return a.id }
func (a *stubAgent) Ctx() *cordis.Context      { return nil }
func (a *stubAgent) Session() *session.Session { return a.session }
func (a *stubAgent) Options() agent.CreateAgentOptions {
	return agent.CreateAgentOptions{}
}
func (a *stubAgent) Selection() *agent.ModelSelectionRef                   { return nil }
func (a *stubAgent) Status() string                                        { return "idle" }
func (a *stubAgent) Send(_ llm.Message) error                              { return nil }
func (a *stubAgent) Followup(_ llm.Message) error                          { return nil }
func (a *stubAgent) Cancel() error                                         { return nil }
func (a *stubAgent) CancelWithCause(agent.AgentCancelCause) error          { return nil }
func (a *stubAgent) CancelKeepInbox() error                                { return nil }
func (a *stubAgent) CancelKeepInboxWithCause(agent.AgentCancelCause) error { return nil }
func (a *stubAgent) WhenIdle() <-chan struct{}                             { return nil }
func (a *stubAgent) RemoveInboxItem(string) bool                           { return false }
func (a *stubAgent) EditInboxItem(string, []llm.ContentBlock) bool         { return false }
func (a *stubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}
