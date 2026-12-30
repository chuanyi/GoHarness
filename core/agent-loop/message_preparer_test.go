package agentloop

import (
	"context"
	"errors"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/llm/llm"
)

// fakePreparer rewrites each claimed message and appends one context
// message, or fails (the session-reference seam).
type fakePreparer struct{ fail bool }

func (p *fakePreparer) PrepareMessages(_ context.Context, _ agent.Agent, msgs []llm.Message) ([]llm.Message, error) {
	if p.fail {
		return nil, errors.New("SESSION_REFERENCE_READ_FAILED: boom")
	}
	out := make([]llm.Message, 0, len(msgs)*2)
	for _, m := range msgs {
		m.Content = []llm.ContentBlock{llm.NewTextBlock("prepared: " + m.Content[0].Text)}
		out = append(out, m, llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock("CONTEXT")}, llm.Source{Kind: "session-reference", Form: "recall", Version: 1}))
	}
	return out, nil
}

func userTexts(a agent.Agent) []string {
	var out []string
	for _, ev := range a.Session().Events() {
		if ev.Type != "user/message" {
			continue
		}
		content, _ := ev.Data.(map[string]any)["content"].([]any)
		if len(content) > 0 {
			text, _ := content[0].(map[string]any)["text"].(string)
			out = append(out, text)
		}
	}
	return out
}

// The loop logs what the preparer returns — the rewritten direct message
// followed by its context message — instead of the raw claim.
func TestMessagePreparerOutputIsLogged(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	if _, err := ctx.Provide(agent.MessagePreparerService, agent.MessagePreparer(&fakePreparer{}), nil); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("hello")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	got := userTexts(a)
	if len(got) != 2 || got[0] != "prepared: hello" || got[1] != "CONTEXT" {
		t.Fatalf("logged user messages = %q", got)
	}
}

// A preparation failure ends the turn with an UNKNOWN error (dsh: a
// throwing pre-step listener) and the claim is not logged.
func TestMessagePreparerFailureEndsTurn(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	if _, err := ctx.Provide(agent.MessagePreparerService, agent.MessagePreparer(&fakePreparer{fail: true}), nil); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("hello")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if got := userTexts(a); len(got) != 0 {
		t.Fatalf("logged user messages = %q, want none", got)
	}
	var reason map[string]any
	for _, ev := range a.Session().Events() {
		if ev.Type == "turn/end" {
			reason, _ = ev.Data.(map[string]any)["reason"].(map[string]any)
		}
	}
	errObj, _ := reason["error"].(map[string]any)
	if reason["kind"] != TurnReasonError || errObj["code"] != "UNKNOWN" {
		t.Fatalf("turn/end reason = %+v", reason)
	}
}
