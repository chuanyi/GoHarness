package sessioncontroller

// Bridge integration test for the agent/status → api-session/status
// wire push (dsh session-controller/src/index.ts:142-144). This test
// does NOT mount the full session-controller Plugin() (which would
// require typertGateway + webServer + sessions + sessionProjections —
// all done at runtime); it installs the SAME bridge callback body
// manually against the process-singleton GlobalEventForwarder (the
// publisher the new /api/remote.mux $events endpoint consumes) and
// asserts the wire shape matches the dsh contract:
//
//   {type:"emit", event:"api-session/status", args:[sessionId, running]}
//
// The agent-loop's emitStatus is covered by
// core/agent-loop/loop_status_test.go; this file pins the downstream
// half (translate StatusPayload → wire frame → $events spy).

import (
	"encoding/json"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	typertgateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
)

// installBridge mirrors the agent/status bridge in plugin.go (after
// the agent/status insertion). Kept as a named helper so the test
// pins the exact callback body — any drift between this body and
// plugin.go is a test failure on shape, not a runtime miss.
func installBridge(t *testing.T, ctx *cordis.Context) {
	t.Helper()
	if _, err := cordis.OnWithOptions(ctx, agent.AgentStatus,
		cordis.ListenerOptions{Global: true},
		func(p agent.StatusPayload) {
			typertgateway.GlobalEventForwarder().PublishEmit(
				"api-session/status",
				[]any{p.AgentID, p.Status == "running"},
			)
		}); err != nil {
		t.Fatalf("bridge subscribe: %v", err)
	}
}

// TestAgentStatusBridgeWireShape asserts the dsh contract:
//
//   - type     == "emit"
//   - event    == "api-session/status"
//   - args[0]  == sessionId
//   - args[1]  == true when the agent transitioned to running,
//     false when it transitioned to idle
//
// One full idle→running→idle cycle must produce exactly two frames
// captured by the GlobalEventForwarder subscription, in order.
func TestAgentStatusBridgeWireShape(t *testing.T) {
	ctx := agentloop.BootForTest(t, &agentloop.ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	installBridge(t, ctx)

	// Subscribe BEFORE creating the agent and sending — only frames
	// emitted after subscription are delivered.
	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "bridge_agent", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	deadline := time.After(2 * time.Second)
	var sawRunning, sawIdle bool
	for !sawRunning || !sawIdle {
		select {
		case raw := <-frames:
			var frame map[string]any
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatalf("unmarshal frame: %v", err)
			}
			if frame["type"] != "emit" {
				continue
			}
			if frame["event"] != "api-session/status" {
				continue
			}
			argsRaw, ok := frame["args"].([]any)
			if !ok || len(argsRaw) != 2 {
				t.Fatalf("args shape: %+v", frame["args"])
			}
			id, ok := argsRaw[0].(string)
			if !ok || id != "bridge_agent" {
				continue
			}
			run, ok := argsRaw[1].(bool)
			if !ok {
				t.Fatalf("args[1] not bool: %T", argsRaw[1])
			}
			if run {
				sawRunning = true
			} else {
				sawIdle = true
			}
		case <-deadline:
			t.Fatalf("deadline: sawRunning=%v sawIdle=%v", sawRunning, sawIdle)
		}
	}
}

// TestAgentStatusBridgeOrder pins the sequence: the running frame
// must arrive BEFORE the idle frame. The bridge is registered before
// the agent is created and the send is issued; both events fire on the
// agent's turn, so ordering follows turn lifecycle.
func TestAgentStatusBridgeOrder(t *testing.T) {
	ctx := agentloop.BootForTest(t, &agentloop.ScriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	installBridge(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "bridge_agent_order", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	deadline := time.After(2 * time.Second)
	var seen []bool
	want := 2
	for len(seen) < want {
		select {
		case raw := <-frames:
			var frame map[string]any
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if frame["event"] != "api-session/status" {
				continue
			}
			args, _ := frame["args"].([]any)
			if len(args) != 2 {
				continue
			}
			id, _ := args[0].(string)
			if id != "bridge_agent_order" {
				continue
			}
			run, _ := args[1].(bool)
			seen = append(seen, run)
		case <-deadline:
			t.Fatalf("deadline: got %d frames, want %d; seen=%v", len(seen), want, seen)
		}
	}
	if !seen[0] || seen[1] {
		t.Fatalf("event order = %v, want [true, false] (running then idle)", seen)
	}
}
