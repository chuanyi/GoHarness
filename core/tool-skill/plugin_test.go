// Wire + behavior tests for tool-skill (Go port of @deepseek-ai/dsh-tool-skill).
package toolskill_test

import (
	"context"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/skill"
	"go-harness/core/tool-skill"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// fakeProvider serves a fixed catalog; reused from skill test fixtures.
type fakeProvider struct {
	name    string
	entries []skill.Definition
}

func (f *fakeProvider) ProviderName() string     { return f.name }
func (f *fakeProvider) List() []skill.Definition { return f.entries }
func (f *fakeProvider) Rank() int                { return 0 }

// stubAgent implements agent.Agent with the bare surface the pre-step
// listener touches (mirrors core/agent-instructions/plugin_test.go).
type stubAgent struct {
	id      string
	session *session.Session
}

func (a *stubAgent) ID() string                                            { return a.id }
func (a *stubAgent) Ctx() *cordis.Context                                  { return nil }
func (a *stubAgent) Session() *session.Session                             { return a.session }
func (a *stubAgent) Options() agent.CreateAgentOptions                     { return agent.CreateAgentOptions{} }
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

// mount wires a fresh cordis context with skill.Registry + tools runtime
// + tool-skill plugin. Tests then directly manipulate the registry
// (Register a fake provider) to control the catalog.
func mount(t *testing.T) (*cordis.Context, *skill.Registry, *tools.ToolRuntime) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(skill.Plugin(), nil); err != nil {
		t.Fatalf("mount skill: %v", err)
	}
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(toolskill.Plugin(), nil); err != nil {
		t.Fatalf("mount tool-skill: %v", err)
	}
	reg, ok := cordis.GetAs[*skill.Registry](ctx, skill.ServiceName)
	if !ok {
		t.Fatal("registry missing")
	}
	rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		t.Fatal("tools runtime missing")
	}
	return ctx, reg, rt
}

// TestPluginNamePinned pins the cordis plugin id and the source-kind
// discriminator. The wire schema (`source.kind='skill-invocation'`) is
// the visible contract to the durable log + the front-end SkillRow.
func TestPluginNamePinned(t *testing.T) {
	if toolskill.PluginName != "tool-skill" {
		t.Fatalf("PluginName drift: %q", toolskill.PluginName)
	}
	if toolskill.SourceKindInvocation != "skill-invocation" {
		t.Fatalf("SourceKind drift: %q", toolskill.SourceKindInvocation)
	}
}

// TestInvokedSkillNames covers the slash-token regex across the
// dsh-cited boundary cases (packages/skill/tool-skill/tests/tool-skill
// .spec.ts:417-430): start-of-text, mid-sentence after whitespace,
// path-prefix (no match), fraction (no match), trailing punctuation.
func TestInvokedSkillNames(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		{"/echo-back hello world", []string{"echo-back"}},
		{"please run /answer-42 now", []string{"answer-42"}},
		{"first /foo then /bar and /foo again", []string{"foo", "bar"}},
		{"path /usr/bin/foo", nil},
		{"fraction 1/2 cup", nil},
		{"no slash here", nil},
		{"trailing /hyphen-", nil}, // matches require non-trailing-dash name
		{"/a/b", nil},              // path-like: lookahead fails on '/'
		{"multi /foo /bar", []string{"foo", "bar"}},
		{"/FOO", nil}, // regex is lowercase-only
	}
	for _, c := range cases {
		got := toolskill.InvokedSkillNamesForTest(c.text)
		if !stringSliceEqual(got, c.want) {
			t.Errorf("invokedSkillNames(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSkillToolRegistered confirms the model-facing `skill` tool lands
// in the tools runtime registry after Apply (this is B2 — without it,
// the LLM has no way to ask for a skill body).
func TestSkillToolRegistered(t *testing.T) {
	_, _, rt := mount(t)
	def, ok := rt.Get("skill")
	if !ok {
		t.Fatal("skill tool not registered")
	}
	if def.Name != "skill" {
		t.Errorf("tool name drift: %q", def.Name)
	}
	if !def.ConcurrencySafe {
		t.Errorf("skill tool should be concurrency-safe")
	}
	schemas := rt.List()
	var found bool
	for _, s := range schemas {
		if s.Name == "skill" {
			found = true
			if !strings.Contains(s.Description, "skill") {
				t.Errorf("skill description should mention 'skill', got %q", s.Description)
			}
		}
	}
	if !found {
		t.Errorf("skill tool not present in rt.List(): %+v", schemas)
	}
}

// TestSlashInjectionAppendsUserMessage covers B1: typing `/name …`
// at the front-end produces a pre-step that finds the latest user
// message with that slash and appends a user/message whose
// source.kind === "skill-invocation" with the skill body wrapped in
// <skill_content>.
func TestSlashInjectionAppendsUserMessage(t *testing.T) {
	ctx, reg, _ := mount(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{
			{
				Summary: skill.Summary{
					Name: "answer-42", Description: "the magic answer",
					Invocation: skill.InvocationPolicy{ModelInvocable: true, UserInvocable: true},
				},
				Content: "You must answer with the single token: forty-two\n",
			},
		},
	})
	sess := session.NewStore(ctx).Prepare("sess-slash", session.PrepareOptions{Cwd: t.TempDir()})

	// user sends "/answer-42 what is six times seven"
	sess.Append("user/message", map[string]any{
		"role": "user",
		"content": []map[string]any{{
			"type": "text",
			"text": "/answer-42 what is six times seven",
		}},
		"source": map[string]any{"kind": "user"},
	})

	req := &agent.RequestPayload{
		Agent:   &stubAgent{id: "sess-slash", session: sess},
		Turn:    1,
		Step:    1,
		Options: &llm.GenerateOptions{System: "system", Messages: sess.Surface()},
	}
	if _, err := cordis.Waterfall(ctx, agent.RequestEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}

	// Find the appended skill-invocation event
	var hit bool
	for _, ev := range sess.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		src, _ := m["source"].(map[string]any)
		if src["kind"] != toolskill.SourceKindInvocation {
			continue
		}
		hit = true
		if src["name"] != "answer-42" {
			t.Errorf("source.name = %v, want answer-42", src["name"])
		}
		if src["form"] != "instructions" {
			t.Errorf("source.form = %v, want instructions", src["form"])
		}
		text := extractText(m)
		if !strings.Contains(text, "<skill_content name=\"answer-42\">") {
			t.Errorf("content missing skill_content wrapper: %q", text)
		}
		if !strings.Contains(text, "forty-two") {
			t.Errorf("content missing skill body: %q", text)
		}
	}
	if !hit {
		t.Fatalf("expected one skill-invocation user/message appended; events=%d", len(sess.Events()))
	}

	last := req.Options.Messages[len(req.Options.Messages)-1]
	if last.Source.Kind != toolskill.SourceKindInvocation || !strings.Contains(last.Content[0].Text, "forty-two") {
		t.Fatalf("same request did not include the skill instructions: %+v", last)
	}

	// Prompt should also have the catalog appended
	if !strings.Contains(req.Options.System, "<available_skills>") {
		t.Errorf("req.Options.System missing catalog block: %q", req.Options.System)
	}
	if !strings.Contains(req.Options.System, "answer-42") {
		t.Errorf("req.Options.System missing skill name in catalog: %q", req.Options.System)
	}
}

// TestSlashNotReInjectedAcrossSteps ensures the watermark keeps a
// single slash from re-firing on every subsequent request of the
// same turn.
func TestSlashNotReInjectedAcrossSteps(t *testing.T) {
	ctx, reg, _ := mount(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{{
			Summary: skill.Summary{Name: "echo-back", Invocation: skill.InvocationPolicy{UserInvocable: true}},
			Content: "echo body\n",
		}},
	})
	sess := session.NewStore(ctx).Prepare("sess-wm", session.PrepareOptions{Cwd: t.TempDir()})
	sess.Append("user/message", map[string]any{
		"role":    "user",
		"content": []map[string]any{{"type": "text", "text": "/echo-back hi"}},
		"source":  map[string]any{"kind": "user"},
	})
	sess.Append("request/header", map[string]any{})
	for _, text := range []string{"/echo-back first", "/echo-back second"} {
		sess.Append("user/message", llm.Message{
			Role: llm.RoleUser, Content: []llm.ContentBlock{llm.NewTextBlock(text)}, Source: llm.Source{Kind: "user"},
		})
	}
	for step := 1; step <= 3; step++ {
		req := &agent.RequestPayload{
			Agent: &stubAgent{id: "sess-wm", session: sess},
			Turn:  1, Step: step, Options: &llm.GenerateOptions{Messages: sess.Surface()},
		}
		if _, err := cordis.Waterfall(ctx, agent.RequestEvent, req, func() (any, error) {
			return nil, nil
		}); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
	}
	count := 0
	for _, ev := range sess.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, _ := ev.Data.(map[string]any)
		if src, _ := m["source"].(map[string]any); src["kind"] == toolskill.SourceKindInvocation {
			count++
		}
	}
	if count != 2 {
		t.Errorf("expected one invocation for each new prompt and none for history, got %d", count)
	}
}

// TestUnknownSlashIsSilentlyIgnored — a `/name` that doesn't resolve
// must not throw or append anything; the model simply sees the raw
// text.
func TestUnknownSlashIsSilentlyIgnored(t *testing.T) {
	ctx, _, _ := mount(t) // empty registry
	sess := session.NewStore(ctx).Prepare("sess-no", session.PrepareOptions{Cwd: t.TempDir()})
	sess.Append("user/message", map[string]any{
		"role":    "user",
		"content": []map[string]any{{"type": "text", "text": "/no-such-skill what"}},
		"source":  map[string]any{"kind": "user"},
	})
	req := &agent.RequestPayload{
		Agent: &stubAgent{id: "sess-no", session: sess},
		Turn:  1, Step: 1, Options: &llm.GenerateOptions{Messages: sess.Surface()},
	}
	if _, err := cordis.Waterfall(ctx, agent.RequestEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}
	count := 0
	for _, ev := range sess.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, _ := ev.Data.(map[string]any)
		if src, _ := m["source"].(map[string]any); src["kind"] == toolskill.SourceKindInvocation {
			count++
		}
	}
	if count != 0 {
		t.Errorf("unknown slash should produce no injection, got %d", count)
	}
}

// TestNonUserInvocableSkillExcludedFromSlashInjection — a skill whose
// invocation.userInvocable=false (dsh frontmatter
// `user-invocable: false`) must NOT be injected even when typed.
func TestNonUserInvocableSkillExcludedFromSlashInjection(t *testing.T) {
	ctx, reg, _ := mount(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{{
			Summary: skill.Summary{
				Name:       "hidden",
				Invocation: skill.InvocationPolicy{UserInvocable: false, ModelInvocable: true},
			},
			Content: "should not be injected\n",
		}},
	})
	sess := session.NewStore(ctx).Prepare("sess-hide", session.PrepareOptions{Cwd: t.TempDir()})
	sess.Append("user/message", map[string]any{
		"role":    "user",
		"content": []map[string]any{{"type": "text", "text": "/hidden now"}},
		"source":  map[string]any{"kind": "user"},
	})
	req := &agent.RequestPayload{
		Agent: &stubAgent{id: "sess-hide", session: sess},
		Turn:  1, Step: 1, Options: &llm.GenerateOptions{Messages: sess.Surface()},
	}
	if _, err := cordis.Waterfall(ctx, agent.RequestEvent, req, func() (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("Waterfall: %v", err)
	}
	for _, ev := range sess.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, _ := ev.Data.(map[string]any)
		if src, _ := m["source"].(map[string]any); src["kind"] == toolskill.SourceKindInvocation {
			t.Errorf("hidden skill must not be slash-injectable, got event %+v", m)
		}
	}
}

// TestSkillToolExecuteSuccess runs the executor against a registry that
// has a model-invocable skill; the raw {name, provider, description,
// content, resourceBase} shape comes back.
func TestSkillToolExecuteSuccess(t *testing.T) {
	_, reg, rt := mount(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{{
			Summary: skill.Summary{
				Name: "answer-42", Description: "the magic answer",
				Invocation: skill.InvocationPolicy{ModelInvocable: true, UserInvocable: true},
			},
			Content:      "forty-two\n",
			ResourceBase: "/home/user/.go-harness/skills",
		}},
	})
	def, _ := rt.Get("skill")
	out, err := def.Execute(nil, map[string]any{"name": "answer-42"}, tools.RunContext{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("execute result not a map: %T", out)
	}
	if m["name"] != "answer-42" || m["content"] != "forty-two\n" {
		t.Errorf("execute result shape: %+v", m)
	}
	if m["resourceBase"] != "/home/user/.go-harness/skills" {
		t.Errorf("execute result missing resourceBase: %+v", m)
	}
}

// TestSkillToolExecuteNotModelInvocable — invoking a modelInvocable=false
// skill returns a structured error code (not an exception) so the LLM
// sees a usable diagnostic.
func TestSkillToolExecuteNotModelInvocable(t *testing.T) {
	_, reg, rt := mount(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{{
			Summary: skill.Summary{
				Name:       "secret",
				Invocation: skill.InvocationPolicy{ModelInvocable: false, UserInvocable: true},
			},
			Content: "do not read\n",
		}},
	})
	def, _ := rt.Get("skill")
	out, err := def.Execute(nil, map[string]any{"name": "secret"}, tools.RunContext{})
	if err != nil {
		t.Fatalf("Execute returned Go error (expected structured code): %v", err)
	}
	m := out.(map[string]any)
	if m["code"] != "skill-not-model-invocable" {
		t.Errorf("expected skill-not-model-invocable code, got %+v", m)
	}
}

// TestSkillToolExecuteUnknown — unknown skill name returns
// skill-not-found (mirrors dsh error code).
func TestSkillToolExecuteUnknown(t *testing.T) {
	_, _, rt := mount(t)
	def, _ := rt.Get("skill")
	out, _ := def.Execute(nil, map[string]any{"name": "ghost"}, tools.RunContext{})
	m := out.(map[string]any)
	if m["code"] != "skill-not-found" {
		t.Errorf("expected skill-not-found, got %+v", m)
	}
}

// TestSkillToolRender — successful result renders as <skill_content>,
// error result renders as a single text line that names the code.
func TestSkillToolRender(t *testing.T) {
	_, _, rt := mount(t)
	def, _ := rt.Get("skill")

	// success path
	blocks, err := def.Render(nil, map[string]any{
		"name":    "answer-42",
		"content": "forty-two\n",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if len(blocks) != 1 || blocks[0].Type != "text" {
		t.Fatalf("expected 1 text block, got %+v", blocks)
	}
	if !strings.Contains(blocks[0].Text, `<skill_content name="answer-42">`) {
		t.Errorf("rendered text missing wrapper: %q", blocks[0].Text)
	}

	// error path
	blocks, _ = def.Render(nil, map[string]any{
		"code":    "skill-not-found",
		"message": "skill \"x\" not found",
	})
	if len(blocks) != 1 || !strings.Contains(blocks[0].Text, "skill tool error") {
		t.Errorf("error render wrong: %+v", blocks)
	}
}

// extractText concatenates every text block of a user/message data map.
// (Mirror of the unexported helper in plugin.go; tests need to read
// back what the listener appended.)
func extractText(m map[string]any) string {
	content, _ := m["content"].([]any)
	var sb strings.Builder
	for _, c := range content {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if cm["type"] != "text" {
			continue
		}
		s, ok := cm["text"].(string)
		if !ok {
			continue
		}
		sb.WriteString(s)
	}
	return sb.String()
}
