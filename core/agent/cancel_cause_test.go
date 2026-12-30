package agent

import (
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
)

// TestCancelWithCause_StoresCauseOnAgent: CancelWithCause is a thin
// extension of Cancel — it must (a) accept any AgentCancelCause without
// panicking, and (b) return nil like Cancel does. The cause is recorded
// in the next turn/end reason.reason field via turnEndAborted(a.cancelCause),
// which is exercised end-to-end by subagent-inprocess/driver_test.go's
// TestCancelledRunAborts. Here we only pin the Agent surface contract.
func TestCancelWithCause_StoresCauseOnAgent(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})
	a, err := reg.Create(ctx, CreateAgentOptions{ID: "cause_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	for _, cause := range []AgentCancelCause{
		{Kind: "user"},
		{Kind: "parent", Reason: "interrupt from parent"},
		{Kind: "disposed"},
		{Kind: "hook", Reason: "tool rejected"},
		{},
	} {
		if err := a.CancelWithCause(cause); err != nil {
			t.Errorf("CancelWithCause(%+v) = %v, want nil", cause, err)
		}
	}
}

// TestErrorPayload_CarriesFailure: agent/error carries the structured
// LlmFailure when the failure originated in the LLM adapter; non-LLM
// errors carry Err but no Failure. Listeners can read either, with
// Failure preferred.
func TestErrorPayload_CarriesFailure(t *testing.T) {
	ctx, _ := bootRegistry(t)

	var sawFailure, sawErrOnly bool
	if _, err := cordis.OnWithOptions(ctx, AgentError,
		cordis.ListenerOptions{Global: true},
		func(p ErrorPayload) {
			if p.Failure != nil {
				sawFailure = true
				if p.Failure.Code != llm.CodeProvider || p.Failure.Message == "" {
					t.Errorf("Failure = %+v, want Code=%q and non-empty message",
						p.Failure, llm.CodeProvider)
				}
			} else {
				sawErrOnly = true
				if p.Err == "" {
					t.Errorf("non-LLM error must still carry Err: %+v", p)
				}
			}
		}); err != nil {
		t.Fatal(err)
	}

	// Build the two payload variants that the loop emits via emitError.
	// We don't need to drive the loop here — the test pins the contract
	// that listeners see Failure set on LLM-origin errors and Err-only
	// on non-LLM errors.
	llmPayload := ErrorPayload{
		AgentID: "err_1",
		Err:     "model call failed",
		Turn:    1, Step: 1,
		Failure: &llm.LlmFailure{Code: llm.CodeProvider, Message: "upstream 500"},
	}
	nonLLMPayload := ErrorPayload{
		AgentID: "err_1",
		Err:     "request waterfall rejected the prompt",
		Turn:    1, Step: 1,
	}

	cordis.EmitScoped(ctx, AgentError,
		ctx.ScopeFilter("agents"), llmPayload)
	cordis.EmitScoped(ctx, AgentError,
		ctx.ScopeFilter("agents"), nonLLMPayload)

	if !sawFailure {
		t.Errorf("listener never saw a payload with Failure set")
	}
	if !sawErrOnly {
		t.Errorf("listener never saw a non-LLM payload (Failure == nil)")
	}
}
