package agentloop

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// A post-execute listener's additionalContexts (dsh acceptContext) must
// reach the model at the next step boundary, never between the tool call
// and its result: an assistant tool_calls message not immediately followed
// by its tool messages is a provider 400 ("insufficient tool messages
// following tool_calls message"), and the poisoned history fails every
// later request of the session. Regression: repeat-tool-reminder logged its
// nudge mid-call.
func TestAdditionalContextsLandAfterToolResult(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	if _, err := cordis.OnWaterfall(ctx, tools.PostExecuteEvent, func(post *tools.PostExecuteRequest, next func() (any, error)) (any, error) {
		res, err := next()
		post.AdditionalContexts = append(post.AdditionalContexts, llm.NewMessage(llm.RoleUser,
			[]llm.ContentBlock{llm.NewTextBlock("nudge")}, llm.Source{Kind: "plugin", Plugin: "probe", Form: "notice"}))
		return res, err
	}); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_ctx", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// Log order: the nudge is not logged before the tool result.
	sawCall, sawResult, nudgeAfterResult := false, false, false
	for _, ev := range a.Session().Events() {
		switch ev.Type {
		case "tool/call":
			sawCall = true
		case "tool/result":
			sawResult = true
		case "user/message":
			if sawCall && !sawResult {
				t.Fatalf("user/message logged between tool/call and tool/result: %+v", ev.Data)
			}
			if sawResult {
				nudgeAfterResult = true
			}
		}
	}
	if !nudgeAfterResult {
		t.Fatal("additional context never reached the session after the tool result")
	}

	// Model view: every assistant tool-call message is immediately
	// followed by its tool result, and the nudge comes after it.
	surface := a.Session().Surface()
	for i, m := range surface {
		if m.Role != llm.RoleAssistant {
			continue
		}
		for _, b := range m.Content {
			if b.Type != llm.BlockToolCall {
				continue
			}
			if i+1 >= len(surface) || surface[i+1].Role != llm.RoleTool {
				t.Fatalf("tool call %s not followed by its tool result: surface %+v", b.CallID, surface)
			}
		}
	}
	found := false
	for _, m := range surface {
		if m.Role == llm.RoleUser && len(m.Content) > 0 && m.Content[0].Text == "nudge" {
			found = true
		}
	}
	if !found {
		t.Fatalf("nudge missing from the model surface: %+v", surface)
	}
}
