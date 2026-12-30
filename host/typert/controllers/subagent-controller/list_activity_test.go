package subagentcontroller_test

// Regression tests for the "subagent dropdown shows '正在运行' after
// the agent has finished" bug.
//
// Root cause (Phase B/C debt, surfaced 2026-09-16 after the chevron
// fix landed): subagents/list RPC returned activity="running" for
// any subagent child whose session was still in the live store. The
// session stays in the live store after the agent is disposed
// (one-shot subagent teardown: core/subagent/continuation.go:942
// calls agents.Dispose but does not dispose the session), so a
// finished child returned "running" forever. The FE's dropdown
// opened via refreshSubagents then showed "正在运行" even after
// switching sessions and back (refreshSubagents re-pulled the same
// stale value).
//
// The fix: handleList (subagent-controller/plugin.go) defaults
// activity to "inactive" and only overrides to "running" when
// AgentRegistry.Get returns a live agent with Status() == "running".
// The agent registry is the sole authority for "is this subagent
// currently running" — list.go's store-presence heuristic is no
// longer consulted (the controller is the single source of truth).
//
// The tests below pin the "inactive" half (the bug's symptom
// surface) and the "agent disposed" regression case. The "running"
// positive case is verified by code review and the existing tests;
// adding it here would require racing the agent-loop's async
// status transitions, which adds flakiness without strengthening
// the regression net.
//
// Harness setup uses agentloop.BootForTest so we get a real
// AgentRegistry with a ScriptAdapter factory. We then create
// agents directly via reg.Create — agents default to "idle"
// (Status() returns "idle"), which is what we need for the
// "inactive" tests.

import (
	"encoding/json"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	"go-harness/core/session"
	subagentsvc "go-harness/core/subagent"
	subagentcontroller "go-harness/host/typert/controllers/subagent-controller"
	gateway "go-harness/host/typert/gateway"
	"gocordis/loader"
)

// newActivityHarness mounts the subagent-controller against the
// agent-loop's boot harness (real AgentRegistry + ScriptAdapter
// factory) plus a real session store so handleList can reach both.
// Returns the gateway so each test can drive the RPC directly via
// the helpers in plugin_test.go (call / SubagentListResult).
func newActivityHarness(t *testing.T) (*gateway.Gateway, *cordis.Context, *agent.AgentRegistry, *session.Store) {
	t.Helper()
	ctx := agentloop.BootForTest(t, &agentloop.ScriptAdapter{})

	// agentloop.BootForTest already mounted session.Plugin() which
	// provides "sessions". Fetch that store directly so we can
	// stage sessions in-process for the activity tests.
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		t.Fatal("sessions service missing from agent-loop boot harness")
	}

	// Real SubagentRuntime so handleList reaches ListChildren.
	runtime := subagentsvc.NewRuntime(ctx)
	if _, err := ctx.Provide("subagents", runtime, nil); err != nil {
		t.Fatal(err)
	}

	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}

	plugin, ok := loader.Resolve("subagent-controller")
	if !ok {
		t.Fatal("subagent-controller not registered")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	t.Cleanup(func() { _ = ctx.Dispose() })

	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	return gw, ctx, reg, store
}

// TestListActivity_InactiveWhenNoAgentEver pins the case where the
// subagent child is in the live store but no agent was ever
// registered (cold/restored from persistence). Pre-fix the RPC
// returned activity="running" (store-presence heuristic); post-fix
// it returns "inactive" because the agent registry is the sole
// authority. The FE dropdown must NOT show "正在运行" for a cold
// child that has no live agent.
func TestListActivity_InactiveWhenNoAgentEver(t *testing.T) {
	gw, _, _, store := newActivityHarness(t)

	const parentID = "parent_noagent"
	const childID = "child_noagent"
	store.PrepareWithSeed(parentID, session.PrepareOptions{Cwd: "E:/work"}, 0)
	child := store.PrepareWithSeed(childID, session.PrepareOptions{
		ParentSession: parentID,
		Origin:        "subagent",
		Cwd:           "E:/work",
	}, 0)
	// Append a subagent/descriptor so FoldDescriptor returns ok (the
	// listing omits creation-window children without a descriptor).
	appendDescriptor(t, child, "spawn", "test child", subagentsvc.DescriptorModeOneShot)
	// No agent.Create call.

	val, rpcErr := call(t, gw, "subagents/list", map[string]any{"parentSessionId": parentID})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	var result SubagentListResult
	if err := json.Unmarshal(val, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	row := findChildRow(t, result.Entries, childID)
	if row.Activity != "inactive" {
		t.Fatalf("activity = %q, want \"inactive\" (no agent in registry → not running; pre-fix bug returned \"running\")", row.Activity)
	}
}

// TestListActivity_InactiveWhenAgentIdle pins the case where an
// agent exists in the registry but its Status() is "idle" (the
// default state after reg.Create without Send). Pre-fix and
// post-fix both return "inactive" here, but the test locks in the
// contract so a future "Status()==” check" refactor doesn't
// silently flip this to "running".
func TestListActivity_InactiveWhenAgentIdle(t *testing.T) {
	gw, ctx, reg, store := newActivityHarness(t)

	const parentID = "parent_idle"
	const childID = "child_idle"
	store.PrepareWithSeed(parentID, session.PrepareOptions{Cwd: "E:/work"}, 0)
	child := store.PrepareWithSeed(childID, session.PrepareOptions{
		ParentSession: parentID,
		Origin:        "subagent",
		Cwd:           "E:/work",
	}, 0)
	appendDescriptor(t, child, "spawn", "idle child", subagentsvc.DescriptorModeOneShot)
	if _, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID: childID, Provider: "test", Model: "m",
	}); err != nil {
		t.Fatal(err)
	}
	// Agent is now alive but Status() == "idle" (no Send call).

	val, rpcErr := call(t, gw, "subagents/list", map[string]any{"parentSessionId": parentID})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	var result SubagentListResult
	if err := json.Unmarshal(val, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	row := findChildRow(t, result.Entries, childID)
	if row.Activity != "inactive" {
		t.Fatalf("activity = %q, want \"inactive\" (agent idle is not running)", row.Activity)
	}
}

// TestListActivity_InactiveAfterAgentDisposed is the regression
// test for the user-reported bug. Stages:
//
//  1. parent + child sessions in the live store
//  2. agent created in the registry (matches when subagent runtime
//     spawns the child)
//  3. agent DISPOSED (simulates one-shot subagent teardown at
//     core/subagent/continuation.go:942 — agents.Dispose() removes
//     the agent from the registry; the session stays in the store)
//  4. handleList called → MUST return activity="inactive"
//
// Pre-fix: handleList used entry.Activity from list.go which
// defaulted to "running" because candidate.live != nil. The session
// remained in the store after agent dispose, so the RPC perpetually
// reported "running" — the FE dropdown showed "正在运行" forever.
func TestListActivity_InactiveAfterAgentDisposed(t *testing.T) {
	gw, ctx, reg, store := newActivityHarness(t)

	const parentID = "parent_finished"
	const childID = "child_finished"
	store.PrepareWithSeed(parentID, session.PrepareOptions{Cwd: "E:/work"}, 0)
	child := store.PrepareWithSeed(childID, session.PrepareOptions{
		ParentSession: parentID,
		Origin:        "subagent",
		Cwd:           "E:/work",
	}, 0)
	appendDescriptor(t, child, "spawn", "finished child", subagentsvc.DescriptorModeOneShot)
	if _, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID: childID, Provider: "test", Model: "m",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate one-shot subagent teardown (matches
	// continuation.go:942): agents.Dispose() removes the agent from
	// the registry; the session stays in the store. This is the
	// precondition for the user-reported bug.
	if err := reg.Dispose(childID); err != nil {
		t.Fatalf("dispose agent: %v", err)
	}
	// Sanity: session still in the store (the bug's precondition).
	if _, ok := store.Get(childID); !ok {
		t.Fatal("precondition violated: session must still be in the live store after agent.Dispose()")
	}
	// Sanity: agent gone from the registry.
	if _, ok := reg.Get(childID); ok {
		t.Fatal("precondition violated: agent must NOT be in the registry after Dispose()")
	}

	val, rpcErr := call(t, gw, "subagents/list", map[string]any{"parentSessionId": parentID})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	var result SubagentListResult
	if err := json.Unmarshal(val, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	row := findChildRow(t, result.Entries, childID)
	if row.Activity != "inactive" {
		t.Fatalf("activity = %q, want \"inactive\" (agent disposed → not running; "+
			"the stale-state bug pre-fix returned \"running\" because the session was still in the store)",
			row.Activity)
	}
}

// TestListActivity_HandlesParentAvailableFromRegistry pins the
// secondary wire field: parentAvailable MUST be derived from the
// agent registry (not the session store), so a parent that has been
// disposed reports parentAvailable=false even when its session is
// still in the store. This is the same "live-agent-registry is
// the source of truth" invariant the activity field depends on.
func TestListActivity_HandlesParentAvailableFromRegistry(t *testing.T) {
	gw, ctx, reg, store := newActivityHarness(t)

	const parentID = "parent_avail"
	store.PrepareWithSeed(parentID, session.PrepareOptions{Cwd: "E:/work"}, 0)

	// Stage 1: no agent for parent → parentAvailable=false even
	// though session is in the store.
	val, rpcErr := call(t, gw, "subagents/list", map[string]any{"parentSessionId": parentID})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	var result SubagentListResult
	if err := json.Unmarshal(val, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if result.ParentAvailable {
		t.Errorf("parentAvailable=true for a parent with no agent; want false (live agent registry is the source of truth)")
	}

	// Stage 2: agent for parent registered → parentAvailable=true.
	if _, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID: parentID, Provider: "test", Model: "m",
	}); err != nil {
		t.Fatal(err)
	}
	val, rpcErr = call(t, gw, "subagents/list", map[string]any{"parentSessionId": parentID})
	if rpcErr != nil {
		t.Fatalf("list: %+v", rpcErr)
	}
	if err := json.Unmarshal(val, &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !result.ParentAvailable {
		t.Errorf("parentAvailable=false for a parent with an agent; want true")
	}
}

// use the package import to satisfy go vet's reference check.
var _ = subagentcontroller.ServiceName

// --- helpers ---

// findChildRow locates the child row for childID in the listing,
// failing the test if not found.
func findChildRow(t *testing.T, entries []SubagentListRow, childID string) SubagentListRow {
	t.Helper()
	for _, e := range entries {
		if e.Kind == "child" && e.ID == childID {
			return e
		}
	}
	t.Fatalf("no child row for %q in %+v", childID, entries)
	return SubagentListRow{}
}

// appendDescriptor appends a minimal subagent/descriptor event so the
// catalog listing's FoldDescriptor returns ok (children without a
// descriptor are omitted as creation-window candidates — see
// core/subagent/list.go:201-203).
func appendDescriptor(t *testing.T, sess *session.Session, provider, label string, mode string) {
	t.Helper()
	sess.Append("subagent/descriptor", map[string]any{
		"version":  subagentsvc.SubagentDescriptorVersion,
		"mode":     mode,
		"provider": provider,
		"label":    label,
	})
}
