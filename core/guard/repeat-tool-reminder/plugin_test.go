// Wire + behavior tests for repeat-tool-reminder.
package repeattoolreminder_test

import (
	"context"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/guard/repeat-tool-reminder"
	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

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
func (a *stubAgent) Status() string                                { return "idle" }
func (a *stubAgent) Send(_ llm.Message) error                      { return nil }
func (a *stubAgent) Followup(_ llm.Message) error                  { return nil }
func (a *stubAgent) Cancel() error                                 { return nil }
func (a *stubAgent) CancelKeepInbox() error                        { return nil }
func (a *stubAgent) WhenIdle() <-chan struct{}                     { return nil }
func (a *stubAgent) RemoveInboxItem(string) bool                   { return false }
func (a *stubAgent) EditInboxItem(string, []llm.ContentBlock) bool { return false }
func (a *stubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

// mountAll wires the bare minimum: a session + the plugin + a fake tools
// runtime so PostExecuteEvent has a target. The test triggers the
// post-execute waterfall directly with synthetic inputs.
func mountAll(t *testing.T) (*cordis.Context, *session.Session) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "tools",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("tools", rt, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(repeattoolreminder.Plugin(), nil); err != nil {
		t.Fatalf("mount repeat-tool-reminder: %v", err)
	}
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
	s := store.Prepare("sess-A", session.PrepareOptions{})
	return ctx, s
}

// post triggers the post-execute waterfall once for the given call and
// collects any reminder the guard attached into sink.
func post(ctx *cordis.Context, s *session.Session, name string, args any, sink *[]llm.Message) {
	req := &tools.PostExecuteRequest{
		Input: tools.ExecutionInput{
			CallID:    "c-" + name,
			Name:      name,
			Arguments: args,
			AgentID:   "agent-A",
			Session:   s,
			Signal:    context.Background(),
		},
		Result: tools.ExecutionResult{CallID: "c-" + name, Name: name, IsError: false},
	}
	if _, err := cordis.Waterfall(ctx, tools.PostExecuteEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		panic(err)
	}
	*sink = append(*sink, req.AdditionalContexts...)
}

// countReminders counts the guard's reminders in sink, and fails when the
// guard wrote anything to the session log itself: a user/message logged
// mid-call lands between the assistant tool_calls message and its tool
// result, which providers reject (DeepSeek HTTP 400 "insufficient tool
// messages following tool_calls message").
func countReminders(t *testing.T, s *session.Session, sink []llm.Message) int {
	t.Helper()
	for _, ev := range s.Events() {
		if ev.Type == "user/message" {
			t.Fatalf("guard appended user/message to the session log mid-call: %+v", ev.Data)
		}
	}
	n := 0
	for _, m := range sink {
		if m.Role == llm.RoleUser && m.Source.Kind == "plugin" && m.Source.Plugin == "repeat-tool-reminder" {
			n++
		}
	}
	return n
}

// TestPluginNamePinned pins the cordis plugin id.
func TestPluginNamePinned(t *testing.T) {
	if repeattoolreminder.PluginName != "repeat-tool-reminder" {
		t.Fatalf("PluginName drift: %q", repeattoolreminder.PluginName)
	}
	if repeattoolreminder.PluginSourceKind != "plugin" {
		t.Fatalf("PluginSourceKind drift: %q", repeattoolreminder.PluginSourceKind)
	}
	if repeattoolreminder.PluginNameLabel != "repeat-tool-reminder" {
		t.Fatalf("PluginNameLabel drift: %q", repeattoolreminder.PluginNameLabel)
	}
}

// TestNoReminderBelowThreshold ensures the chain does not fire below the
// first threshold (default [3, 5, 8]; first two calls are silent).
func TestNoReminderBelowThreshold(t *testing.T) {
	ctx, s := mountAll(t)
	var sink []llm.Message
	args := losslessjson.MustUnmarshal([]byte(`{"k":"v"}`))
	for i := 0; i < 2; i++ {
		post(ctx, s, "noop", args, &sink)
	}
	if got := countReminders(t, s, sink); got != 0 {
		t.Fatalf("expected 0 reminders below threshold 3, got %d", got)
	}
}

// TestReminderAtFirstThreshold ensures the gentle reminder fires at the
// default first threshold (3).
func TestReminderAtFirstThreshold(t *testing.T) {
	ctx, s := mountAll(t)
	var sink []llm.Message
	args := losslessjson.MustUnmarshal([]byte(`{"k":"v"}`))
	for i := 0; i < 3; i++ {
		post(ctx, s, "noop", args, &sink)
	}
	if got := countReminders(t, s, sink); got != 1 {
		t.Fatalf("expected 1 reminder at first threshold, got %d", got)
	}
	// Verify the gentle reminder text.
	text := sink[len(sink)-1].Content[0].Text
	if !strings.Contains(text, "Carefully analyze the previous result") {
		t.Errorf("expected gentle reminder text, got: %q", text)
	}
}

// TestReminderDetailedAtLaterThreshold ensures the detailed reminder (not
// gentle) fires at later thresholds.
func TestReminderDetailedAtLaterThreshold(t *testing.T) {
	ctx, s := mountAll(t)
	var sink []llm.Message
	args := losslessjson.MustUnmarshal([]byte(`{"k":"v"}`))
	for i := 0; i < 5; i++ {
		post(ctx, s, "noop", args, &sink)
	}
	// First threshold (3) fires gentle; second (5) fires detailed.
	if got := countReminders(t, s, sink); got != 2 {
		t.Fatalf("expected 2 reminders (thresholds 3 + 5), got %d", got)
	}
	reminders := []string{sink[0].Content[0].Text, sink[1].Content[0].Text}
	if len(reminders) != 2 {
		t.Fatalf("expected 2 reminders (thresholds 3 + 5), got %d", len(reminders))
	}
	if !strings.Contains(reminders[1], "Repeated tool call detected") {
		t.Errorf("second reminder should be detailed, got: %q", reminders[1])
	}
	if !strings.Contains(reminders[1], "consecutive_calls: 5") {
		t.Errorf("second reminder should mention count, got: %q", reminders[1])
	}
}

// TestDifferentArgumentsResetsChain ensures the chain resets when the
// arguments change (dsh: key mismatch → count = 1).
func TestDifferentArgumentsResetsChain(t *testing.T) {
	ctx, s := mountAll(t)
	var sink []llm.Message
	post(ctx, s, "noop", losslessjson.MustUnmarshal([]byte(`{"k":"v1"}`)), &sink)
	post(ctx, s, "noop", losslessjson.MustUnmarshal([]byte(`{"k":"v1"}`)), &sink)
	// Different arguments → chain resets, no reminder yet.
	post(ctx, s, "noop", losslessjson.MustUnmarshal([]byte(`{"k":"v2"}`)), &sink)
	post(ctx, s, "noop", losslessjson.MustUnmarshal([]byte(`{"k":"v1"}`)), &sink)
	post(ctx, s, "noop", losslessjson.MustUnmarshal([]byte(`{"k":"v1"}`)), &sink)
	// After reset only 2 consecutive v1 calls — below threshold.
	if got := countReminders(t, s, sink); got != 0 {
		t.Fatalf("expected 0 reminders after chain reset, got %d", got)
	}
}

// TestExcludePatternSkipsTracking confirms tools matching an exclude pattern
// don't participate in the chain.
func TestExcludePatternSkipsTracking(t *testing.T) {
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "tools",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("tools", rt, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(repeattoolreminder.Plugin(), map[string]any{
		"exclude": []string{"noop_*"},
	}); err != nil {
		t.Fatalf("mount: %v", err)
	}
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
	s := store.Prepare("sess-B", session.PrepareOptions{})
	var sink []llm.Message
	args := losslessjson.MustUnmarshal([]byte(`{"k":"v"}`))
	for i := 0; i < 10; i++ {
		post(ctx, s, "noop_other", args, &sink) // doesn't match the exclude pattern
	}
	if got := countReminders(t, s, sink); got != 0 {
		t.Fatalf("expected 0 reminders (no excluded tool called), got %d", got)
	}
}
