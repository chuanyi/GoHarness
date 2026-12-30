package goalcontroller

import (
	"encoding/json"
	"testing"

	"go-harness/core/goal"
	gateway "go-harness/host/typert/gateway"
)

// dsh 0.1.7 scopes goals/* to the agent: the browser posts `agentId`
// beside the `request` / `ref` args. Reading only `sessionId` resolved
// every call against "" and failed with session-not-found.
func TestDecode_AgentScopedGoalArgs(t *testing.T) {
	var create goalCreateReq
	if err := gateway.DecodeEnvelope(json.RawMessage(`{"args":{"agentId":"s1","request":{"objective":"ship it","maxGoalRounds":3}}}`), &create); err != nil {
		t.Fatal(err)
	}
	if create.sessionID() != "s1" || create.Objective != "ship it" || create.MaxGoalRounds != 3 {
		t.Fatalf("create decoded as %+v", create)
	}

	var edit goalEditReq
	if err := gateway.DecodeEnvelope(json.RawMessage(`{"args":{"agentId":"s1","ref":{"id":"g_1","revision":2},"request":{"objective":"again"}}}`), &edit); err != nil {
		t.Fatal(err)
	}
	if edit.sessionID() != "s1" || edit.Ref.ID != "g_1" || edit.Ref.Revision != 2 || edit.Objective == nil || *edit.Objective != "again" {
		t.Fatalf("edit decoded as %+v", edit)
	}

	var pause goalRefReq
	if err := gateway.DecodeEnvelope(json.RawMessage(`{"args":{"agentId":"s1","ref":{"id":"g_1","revision":2}}}`), &pause); err != nil {
		t.Fatal(err)
	}
	if pause.sessionID() != "s1" || pause.Ref.ID != "g_1" {
		t.Fatalf("pause decoded as %+v", pause)
	}

	// Older callers that still post sessionId keep working.
	var legacy goalGetReq
	_ = gateway.DecodeEnvelope(json.RawMessage(`{"args":{"sessionId":"s2"}}`), &legacy)
	if legacy.sessionID() != "s2" {
		t.Fatalf("legacy sessionId decoded as %+v", legacy)
	}
}

// goals/get returns the flat dsh GoalView (GoalSnapshot fields + rounds,
// timestamps and process-local activation), or nothing without a goal.
func TestService_GetView(t *testing.T) {
	ctx, sessions, projections, runtime, a := bootHarness(t)
	svc := NewService(ctx, sessions, projections, runtime)
	if v := svc.Get(a); v != nil {
		t.Fatalf("Get before create = %+v, want nil", v)
	}
	ref, err := svc.Create(a, goal.CreateGoalRequest{Objective: "实现 X", MaxGoalRounds: 4})
	if err != nil {
		t.Fatal(err)
	}
	v := svc.Get(a)
	if v == nil {
		t.Fatal("Get after create = nil")
	}
	w := v.WireView()
	if w["id"] != string(ref.ID) || w["revision"] != ref.Revision || w["objective"] != "实现 X" ||
		w["phase"] != string(goal.GoalPhaseActive) || w["activation"] != string(goal.ActivationArmed) {
		t.Fatalf("wire view = %v", w)
	}
	for _, k := range []string{"maxGoalRounds", "roundsStarted", "createdAt", "updatedAt"} {
		if _, ok := w[k]; !ok {
			t.Fatalf("wire view missing %q: %v", k, w)
		}
	}
}
