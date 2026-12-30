package approval

import (
	"context"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

func newService(t *testing.T) (*session.Store, *Service, *session.Session) {
	t.Helper()
	ctx := cordis.New()
	ss := session.NewStore(ctx)
	svc := New(ctx, ss)
	sess := ss.Prepare("agent_1", session.PrepareOptions{})
	return ss, svc, sess
}

func gate(t *testing.T, svc *Service, name string) (bool, string) {
	t.Helper()
	ok, reason, err := svc.ToolGate(tools.ExecutionInput{
		CallID:    "c1",
		Name:      name,
		Arguments: map[string]any{"index": 1},
		AgentID:   "agent_1",
		Signal:    context.Background(),
	}, &tools.ToolDefinition{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return ok, reason
}

func eventTypes(s *session.Session) []string {
	var out []string
	for _, ev := range s.Events() {
		out = append(out, ev.Type)
	}
	return out
}

func TestPolicyNeverDeniesWithoutDecider(t *testing.T) {
	_, svc, sess := newService(t)
	if err := svc.SetPolicy("agent_1", PolicyNever); err != nil {
		t.Fatal(err)
	}
	ok, reason := gate(t, svc, "todo.remove")
	if ok || !strings.Contains(reason, "never") {
		t.Fatalf("ok=%v reason=%q, want deny", ok, reason)
	}
	// dsh request(): the audit pair is written even when policy "never"
	// decides without asking — asked, then decided "rejected".
	got := strings.Join(eventTypes(sess), ",")
	if !strings.Contains(got, "approval/asked,approval/decided") {
		t.Fatalf("audit pair missing under policy never: %s", got)
	}
	last := sess.Events()[len(sess.Events())-1]
	if m, _ := last.Data.(map[string]any); m["outcome"] != OutcomeRejected {
		t.Fatalf("decided = %v, want rejected", last.Data)
	}
}

func TestHeadlessAskFailsClosed(t *testing.T) {
	_, svc, _ := newService(t)
	ok, reason := gate(t, svc, "todo.remove")
	if ok || !strings.Contains(reason, "headless") {
		t.Fatalf("ok=%v reason=%q, want headless fail-closed", ok, reason)
	}
}

func TestDeciderAllowAndAuditPair(t *testing.T) {
	_, svc, sess := newService(t)
	svc.SetDecider(func(req Request) Outcome {
		if req.ToolName != "todo.remove" {
			t.Fatalf("decider saw %q", req.ToolName)
		}
		return OutcomeAllowedOnce
	})
	ok, _ := gate(t, svc, "todo.remove")
	if !ok {
		t.Fatal("decider allow must grant")
	}
	types := eventTypes(sess)
	// approval/asked must precede approval/decided (audit pair).
	asked, decided := -1, -1
	for i, ty := range types {
		if ty == "approval/asked" {
			asked = i
		}
		if ty == "approval/decided" {
			decided = i
		}
	}
	if asked < 0 || decided < 0 || asked > decided {
		t.Fatalf("audit pair wrong: asked=%d decided=%d in %v", asked, decided, types)
	}
	// The decided event carries allowed-once.
	last := sess.Events()[decided]
	raw, _ := losslessjson.Marshal(last.Data)
	if !strings.Contains(string(raw), OutcomeAllowedOnce) {
		t.Fatalf("decided outcome wrong: %s", raw)
	}
}

func TestDeciderDenyIsCancelled(t *testing.T) {
	_, svc, sess := newService(t)
	svc.SetDecider(func(Request) Outcome { return OutcomeCancelled })
	ok, reason := gate(t, svc, "todo.remove")
	if ok || !strings.Contains(reason, "canceled") {
		t.Fatalf("ok=%v reason=%q, want canceled", ok, reason)
	}
	// Audit pair still recorded for the ask.
	found := false
	for _, ev := range sess.Events() {
		if ev.Type == "approval/decided" {
			raw, _ := losslessjson.Marshal(ev.Data)
			if strings.Contains(string(raw), OutcomeCancelled) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("canceled outcome not audited")
	}
}

func TestPolicyForReadsLatestEvent(t *testing.T) {
	_, svc, sess := newService(t)
	if err := svc.SetPolicy("agent_1", PolicyNever); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPolicy("agent_1", PolicyAsk); err != nil {
		t.Fatal(err)
	}
	if got := svc.PolicyFor("agent_1"); got != PolicyAsk {
		t.Fatalf("policy = %q, want ask (latest wins)", got)
	}
	// The policy events are durable session events.
	found := false
	for _, ev := range sess.Events() {
		if ev.Type == "approval/policy" {
			found = true
		}
	}
	if !found {
		t.Fatal("approval/policy not persisted in session log")
	}
}

type fixedMode string

func (m fixedMode) ModeFor(string) string { return string(m) }

// TestToolGateLeavesStrictEscalationToTheTool: a call escalating to a
// strictly wider mode with a justification is asked by the tool itself
// (with the model's reason), so the gate does not ask a second time; a
// call that merely repeats its standing mode is still gated.
func TestToolGateLeavesStrictEscalationToTheTool(t *testing.T) {
	_, svc, _ := newService(t)
	svc.SetSandboxPolicy(fixedMode("workspace-write"))
	asked := 0
	svc.SetDecider(func(Request) Outcome { asked++; return OutcomeRejected })
	run := func(args map[string]any) bool {
		ok, _, err := svc.ToolGate(tools.ExecutionInput{CallID: "c1", Name: "bash", Arguments: args, AgentID: "agent_1", Signal: context.Background()}, &tools.ToolDefinition{Name: "bash"})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !run(map[string]any{"command": "x", "sandbox_permissions": "danger-full-access", "justification": "needs network"}) || asked != 0 {
		t.Fatalf("strict escalation should pass the gate unasked (asked=%d)", asked)
	}
	if run(map[string]any{"command": "x", "sandbox_permissions": "workspace-write", "justification": "same mode"}) || asked != 1 {
		t.Fatalf("repeating the standing mode must still be gated (asked=%d)", asked)
	}
	if run(map[string]any{"command": "x", "sandbox_permissions": "danger-full-access", "justification": " "}) || asked != 2 {
		t.Fatalf("a blank justification must still be gated (asked=%d)", asked)
	}
}
