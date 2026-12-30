package agentloop

import (
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/llm/llm"
)

// statusSink records every agent/status payload for one agent.
type statusSink struct {
	mu  sync.Mutex
	got []agent.StatusPayload
}

// wait returns the recorded events once at least n arrived (or after a
// short deadline). The loop closes the idle channel before it emits the
// idle status, so WhenIdle can return a moment before the last event.
func (s *statusSink) wait(n int) []agent.StatusPayload {
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		out := append([]agent.StatusPayload(nil), s.got...)
		s.mu.Unlock()
		if len(out) >= n || time.Now().After(deadline) {
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// collectStatusEvents subscribes to agent.AgentStatus with Global:true
// (mandatory for EmitScoped on the agent's IsolateShared("agents", id)
// subtree) and records every payload for the named agent.
func collectStatusEvents(t *testing.T, ctx *cordis.Context, agentID string) *statusSink {
	t.Helper()
	sink := &statusSink{}
	if _, err := cordis.OnWithOptions(ctx, agent.AgentStatus,
		cordis.ListenerOptions{Global: true},
		func(p agent.StatusPayload) {
			if p.AgentID == agentID {
				sink.mu.Lock()
				sink.got = append(sink.got, p)
				sink.mu.Unlock()
			}
		}); err != nil {
		t.Fatalf("subscribe agent/status: %v", err)
	}
	return sink
}

// TestAgentStatusFiresOnTransition pins the dsh parity contract from
// packages/core/agent-loop/src/agent.ts:113-120: setPhase emits
// agent/status ONLY on transition (status !== previousStatus). A single
// idle→running→idle cycle must produce exactly 2 events, in order.
func TestAgentStatusFiresOnTransition(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_status_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	sink := collectStatusEvents(t, ctx, "agent_status_1")

	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	got := sink.wait(2)
	if len(got) != 2 {
		t.Fatalf("agent/status events = %d, want 2 (idle→running, running→idle); events=%+v", len(got), got)
	}
	if got[0].Status != "running" {
		t.Fatalf("events[0].Status = %q, want running", got[0].Status)
	}
	if got[1].Status != "idle" {
		t.Fatalf("events[1].Status = %q, want idle", got[1].Status)
	}
	if a.Status() != "idle" {
		t.Fatalf("post-turn Status() = %q, want idle", a.Status())
	}
}

// TestAgentStatusQueuedSendIsNoTransition guards the transition-only
// guard: a Send that arrives while the agent is already running takes the
// queue path (loop.go:194-198) and MUST NOT emit agent/status. Two
// back-to-back Sends in a single boot produce exactly 2 events total,
// not 4.
func TestAgentStatusQueuedSendIsNoTransition(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_status_2", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	sink := collectStatusEvents(t, ctx, "agent_status_2")

	// Two back-to-back sends; the second is queued (no status change).
	if err := a.Send(llm.NewUserMessage("第一条")); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("第二条")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	got := sink.wait(2)
	if len(got) != 2 {
		t.Fatalf("agent/status events = %d, want 2 (queue path must NOT fire); events=%+v", len(got), got)
	}
	if got[0].Status != "running" || got[1].Status != "idle" {
		t.Fatalf("event sequence = %+v, want [running, idle]", got)
	}
}

// TestAgentStatusInitialIsIdleNoEmit pins the contract that the agent's
// creation-time `status: "idle"` (loop.go:107) does NOT emit. dsh does
// not emit on construction either — the browser's first session.list
// baseline pull already carries the correct running value, and a
// redundant (false) emit at boot would race that baseline.
func TestAgentStatusInitialIsIdleNoEmit(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	sink := collectStatusEvents(t, ctx, "agent_status_3")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_status_3", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status() != "idle" {
		t.Fatalf("initial Status() = %q, want idle", a.Status())
	}
	got := sink.wait(0)
	if len(got) != 0 {
		t.Fatalf("creation-time agent/status events = %d, want 0 (no emit at construction)", len(got))
	}
}
