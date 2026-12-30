package agentloop

// Tests for the agent/pre-step waterfall + restoreClaimed behavior.
// The goal-round-driver's race fence lands here in Phase 3b-γ; the tests
// pin the kernel seam so listener errors and listener-set Reject paths
// stay deterministic across driver + non-driver writers.

import (
	"sort"
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// listenerErr lets the test inject a stable sentinel from the pre-step
// listener without colliding with the loop's existing error taxonomy.
type listenerErr struct{ msg string }

func (e *listenerErr) Error() string { return e.msg }

// collectDiscarded subscribes to agent/inbox/discarded on the agent-scoped
// ctx and returns a sink that records every discarded message id.
// The agent events are EmitScoped with a "agents" ScopeFilter, so the
// listener needs Global: true to receive them (memory:
// go-harness-agent-status-push-2026-09).
func collectDiscarded(t *testing.T, a agent.Agent) *discardSink {
	t.Helper()
	sink := &discardSink{}
	cordis.OnWithOptions(a.Ctx(), agent.AgentInboxDiscarded,
		cordis.ListenerOptions{Global: true},
		func(p agent.InboxDiscardedPayload) {
			sink.add(p.Message.ID)
		})
	return sink
}

type discardSink struct {
	mu  sync.Mutex
	ids []string
}

func (s *discardSink) add(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, id)
}

func (s *discardSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.ids))
	copy(out, s.ids)
	sort.Strings(out)
	return out
}

// inboxOf reads the agent's inbox (test-only accessor via type assertion
// to *ReactLoopAgent). Returns a copy — the loop mutates the slice.
func inboxOf(a *ReactLoopAgent) []llm.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]llm.Message, len(a.inbox))
	copy(out, a.inbox)
	return out
}

func idsOf(msgs []llm.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.ID
	}
	return out
}

// --- restoreClaimed unit-shape tests (no LLM involved) -------------

func TestRestoreClaimed_NoRejectAllKept(t *testing.T) {
	ctx := boot(t, &textAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	sink := collectDiscarded(t, a)
	ra := a.(*ReactLoopAgent)
	claimed := []llm.Message{
		{ID: "m1", Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "a"}}},
		{ID: "m2", Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "b"}}},
	}
	ra.restoreClaimed(claimed, nil)
	got := inboxOf(ra)
	if len(got) != 2 || got[0].ID != "m1" || got[1].ID != "m2" {
		t.Fatalf("inbox = %+v, want m1+m2 prepended", idsOf(got))
	}
	if ds := sink.snapshot(); len(ds) != 0 {
		t.Fatalf("discarded = %v, want none", ds)
	}
}

func TestRestoreClaimed_PartialReject(t *testing.T) {
	ctx := boot(t, &textAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, _ := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	sink := collectDiscarded(t, a)
	ra := a.(*ReactLoopAgent)
	claimed := []llm.Message{
		{ID: "m1", Role: llm.RoleUser},
		{ID: "m2", Role: llm.RoleUser},
		{ID: "m3", Role: llm.RoleUser},
	}
	ra.restoreClaimed(claimed, []string{"m2"})
	got := inboxOf(ra)
	if len(got) != 2 || got[0].ID != "m1" || got[1].ID != "m3" {
		t.Fatalf("inbox = %+v, want m1+m3 prepended (m2 rejected)", idsOf(got))
	}
	if ds := sink.snapshot(); len(ds) != 1 || ds[0] != "m2" {
		t.Fatalf("discarded = %v, want [m2]", ds)
	}
}

func TestRestoreClaimed_AllReject(t *testing.T) {
	ctx := boot(t, &textAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, _ := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	sink := collectDiscarded(t, a)
	ra := a.(*ReactLoopAgent)
	claimed := []llm.Message{
		{ID: "m1", Role: llm.RoleUser},
		{ID: "m2", Role: llm.RoleUser},
	}
	ra.restoreClaimed(claimed, []string{"m1", "m2"})
	if got := inboxOf(ra); len(got) != 0 {
		t.Fatalf("inbox = %+v, want empty", idsOf(got))
	}
	if ds := sink.snapshot(); len(ds) != 2 {
		t.Fatalf("discarded = %v, want [m1 m2]", ds)
	}
}

func TestRestoreClaimed_UnknownIDsKeepsAll(t *testing.T) {
	ctx := boot(t, &textAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, _ := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	sink := collectDiscarded(t, a)
	ra := a.(*ReactLoopAgent)
	claimed := []llm.Message{
		{ID: "real1", Role: llm.RoleUser},
		{ID: "real2", Role: llm.RoleUser},
	}
	// Fence references an ID that never made it into claimed — treat
	// as a no-op for the unknown ID, keep everything (no Discarded
	// emission for IDs that weren't actually claimed).
	ra.restoreClaimed(claimed, []string{"ghost"})
	if got := inboxOf(ra); len(got) != 2 {
		t.Fatalf("inbox = %+v, want both", idsOf(got))
	}
	if ds := sink.snapshot(); len(ds) != 0 {
		t.Fatalf("discarded = %v, want none (unknown ID is not a drop)", ds)
	}
}

func TestRestoreClaimed_EmptyClaimedNoOp(t *testing.T) {
	ctx := boot(t, &textAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, _ := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	sink := collectDiscarded(t, a)
	ra := a.(*ReactLoopAgent)
	ra.restoreClaimed(nil, []string{"m1"})
	if got := inboxOf(ra); len(got) != 0 {
		t.Fatalf("inbox = %+v, want empty", idsOf(got))
	}
	if ds := sink.snapshot(); len(ds) != 0 {
		t.Fatalf("discarded = %v, want none", ds)
	}
}

// --- end-to-end: pre-step listener rejection routes through the kernel ---

// TestPreStepListenerError_AllClaimedRestored pins the post-α-2
// recovery semantics: a listener that errors WITHOUT setting Reject
// pushes the entire claimed batch back to the inbox (best-effort
// recovery). Without this guarantee, a transient listener error would
// silently drop user messages — the surface fold would never see them.
func TestPreStepListenerError_AllClaimedRestored(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	sink := collectDiscarded(t, a)

	// Single listener with a behavior flag — OnWaterfall is additive,
	// so a second registration would chain on top of the first. The
	// flag flips after turn 1 settles.
	var pass bool
	cordis.OnWaterfall(a.Ctx(), agent.PreStepEvent,
		func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
			if !pass {
				return nil, &listenerErr{"transient"}
			}
			return next()
		})

	if err := a.Send(llm.NewUserMessage("hello")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// Turn 1 rejected before logging — log carries no user/message for
	// the first prompt.
	if got := userMessageCount(t, a.Session()); got != 0 {
		t.Fatalf("turn 1 user/message count = %d, want 0 (deferred logging rejected them)", got)
	}

	// Flip to pass-through; the restored message must be claimed +
	// logged on turn 2.
	pass = true
	if err := a.Send(llm.NewUserMessage("retry")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	if got := userMessageCount(t, a.Session()); got != 2 {
		t.Fatalf("total user/message count = %d, want 2 (turn 1 restored + turn 2's own)", got)
	}
	if ds := sink.snapshot(); len(ds) != 0 {
		t.Fatalf("discarded = %v, want none (no Reject → no Discarded)", ds)
	}
}

// TestPreStepListenerReject_OnlyNonRejectedSurvive pins the driver
// fence: a listener that errors WITH pre.Reject set pushes the
// non-rejected messages back to the inbox AND emits Discarded for each
// rejected ID. Rejected messages never reach the session log.
func TestPreStepListenerReject_OnlyNonRejectedSurvive(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, _ := reg.Create(ctx, agent.CreateAgentOptions{ID: "t1", Provider: "test", Model: "m"})
	sink := collectDiscarded(t, a)

	// Capture the ID of the first user message so we can fence it. The
	// capturedID == "" gate ensures only turn 1's claimed message gets
	// rejected; turn 2 (if any) passes through.
	var capturedID string
	cordis.OnWaterfall(a.Ctx(), agent.PreStepEvent,
		func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
			if len(req.Messages) > 0 && capturedID == "" {
				capturedID = req.Messages[0].ID
				req.Reject = []string{capturedID}
				return nil, &listenerErr{"fence"}
			}
			return next()
		})

	if err := a.Send(llm.NewUserMessage("hello")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// Fenced message never reaches the log.
	if found := findUserMessageByText(t, a.Session(), "hello"); found {
		t.Fatalf("rejected message still in log")
	}
	if ds := sink.snapshot(); len(ds) != 1 || ds[0] != capturedID {
		t.Fatalf("discarded = %v, want [%s]", ds, capturedID)
	}
}

// --- helpers --------------------------------------------------------

func userMessageCount(t *testing.T, s *session.Session) int {
	t.Helper()
	n := 0
	for _, ev := range s.Events() {
		if ev.Type == "user/message" {
			n++
		}
	}
	return n
}

// findUserMessageByText scans the session log for a user/message event
// whose first text block equals `text`. Returns true if found.
func findUserMessageByText(t *testing.T, s *session.Session, text string) bool {
	t.Helper()
	for _, ev := range s.Events() {
		if ev.Type != "user/message" {
			continue
		}
		var got llm.Message
		if !decodeMsg(ev, &got) {
			continue
		}
		for _, b := range got.Content {
			if b.Type == llm.BlockText && b.Text == text {
				return true
			}
		}
	}
	return false
}
