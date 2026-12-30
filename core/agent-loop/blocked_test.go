package agentloop

import (
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/llm/llm"
)

// TestPreStepBlockedEndsTurnBlocked: a pre-step listener returning
// agent.ErrStepBlocked (the archived-session gate) ends the turn as
// {kind: "blocked"} without a model request, drops the claimed message
// instead of restoring it, and does not wake the agent again.
func TestPreStepBlockedEndsTurnBlocked(t *testing.T) {
	adapter := &cancelableAdapter{release: make(chan struct{}), yielded: make(chan struct{})}
	close(adapter.release)
	ctx := boot(t, adapter)
	gates := 0
	if _, err := cordis.OnWaterfall(ctx, agent.PreStepEvent, func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
		gates++
		return nil, agent.ErrStepBlocked
	}); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "blocked_a", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("wake")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	<-a.WhenIdle()
	time.Sleep(100 * time.Millisecond)
	if kind := turnEndKind(t, a.Session()); kind != "blocked" {
		t.Fatalf("turn/end kind = %q, want blocked", kind)
	}
	if adapter.calls != 0 {
		t.Fatalf("blocked step made %d model calls", adapter.calls)
	}
	if gates != 1 {
		t.Fatalf("gate consulted %d times; a dropped claim must not respin the agent", gates)
	}
	for _, ev := range a.Session().Events() {
		if ev.Type == "user/message" {
			t.Fatal("the blocked claim must not reach the session log")
		}
	}
}
