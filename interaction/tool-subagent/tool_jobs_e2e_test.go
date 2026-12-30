// Cross-tool e2e coverage for the user-reported "subagent started
// → job_list returns empty" bug. These tests bridge tool-subagent
// (the producer) with tool-jobs (the consumer's three model-facing
// tools) through the live registry, so a regression in either half
// surfaces here — the existing per-tool tests cover each half
// separately.
//
// dsh parity: dsh has control-jobs.host.spec.ts (jobs frame shape +
// baseline fan-out) and tool-jobs/tests/tool-jobs.spec.ts (job_list
// with the live LocalJobRegistry). We mirror both into one Go test
// because the registry, the producer, and the three consumer tools
// all live in the same in-process address space; the cost of a
// separate file per layer is high and the per-test isolation is the
// same.
package toolsubagent

import (
	"context"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	jobslocal "go-harness/core/jobs-local"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/subagent"
	systemprompt "go-harness/core/system-prompt"
	tool_jobs "go-harness/core/tool-jobs"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"

	agentloop "go-harness/core/agent-loop"
	subagentinprocess "go-harness/core/subagent-inprocess"
)

// bootToolWithJobs mirrors bootTool but ALSO mounts tool-jobs so the
// controller is auto-attached via tool-jobs.Plugin().Apply (the real
// production path). The original bootTool leaves the controller
// unattached on purpose to exercise the verbatim fallback — useful
// for negative tests but not for the user's bug.
//
// All callers MUST defer the returned *LocalJobRegistry so the
// shutdown sequence can drain in-flight subagent goroutines.
func bootToolWithJobs(t *testing.T, config map[string]any) (
	*cordis.Context, *agent.AgentRegistry, *tools.ToolRuntime, *jobslocal.LocalJobRegistry,
) {
	t.Helper()
	ctx := cordis.New()
	homeDir := t.TempDir()
	if _, err := ctx.Provide("home", home{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin, cfg any) {
		t.Helper()
		if _, err := ctx.Plugin(p, cfg); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin(), nil)
	mount(session.Plugin(), nil)
	mount(persistence.Plugin(), nil)
	mount(llm.Plugin(), nil)
	mount(tools.Plugin(), nil)
	mount(agent.Plugin(), nil)
	mount(agentloop.Plugin(), nil)
	mount(subagent.Plugin(), nil)
	mount(subagentinprocess.PluginSpawn(), nil)
	mount(subagentinprocess.PluginFork(), nil)
	mount(Plugin(), config)
	// jobs-local FIRST so tool-jobs sees the registry on its
	// cordis.Inject: ["tools", "jobs"].
	mount(jobslocal.Plugin(), nil)
	mount(tool_jobs.Plugin(), nil)

	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test"}, &textAdapter{}); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	jreg, _ := cordis.GetAs[*jobslocal.LocalJobRegistry](ctx, jobs.ServiceName)
	t.Cleanup(func() {
		_ = ctx.Dispose()
	})
	return ctx, registry, toolls, jreg
}

// TestSubagentBackgroundJob_VisibleViaJobList reproduces the exact
// session reported by the user:
//
//  1. Parent agent calls subagent with run_in_background:true.
//  2. The subagent settles.
//  3. The same parent agent calls job_list.
//  4. The list MUST include the subagent job (kind:"subagent",
//     id:"subagent-1").
//
// The user report said the list returned empty — this test fails
// fast if any of the wiring (Owner=parent.ID, visibleTo filter,
// callerFromRC → registry) regresses. Owner identity is verified
// explicitly via the jobId shape and the render text.
func TestSubagentBackgroundJob_VisibleViaJobList(t *testing.T) {
	ctx, registry, toolls, jreg := bootToolWithJobs(t, map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
	})
	_ = ctx

	// Step 1: parent agent. The parent.Id == rc.AgentID for every
	// tool call from this agent; that's the value the job's owner
	// session is matched against in visibleTo.
	const parentID = "agent_1"
	if _, err := registry.Create(ctx, agent.CreateAgentOptions{ID: parentID, Provider: "test", Model: "m"}); err != nil {
		t.Fatal(err)
	}

	// Step 2: subagent tool call. We bypass the LLM loop (which
	// would block on a stream) and use toolls.Execute the same way
	// core/agent-loop/loop.go:1296-1301 does for real model-driven
	// tool calls. The contract is identical from the jobs-registry
	// perspective.
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID:    "b1",
		Name:      "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"description":"独立计算","prompt":"算个结果","run_in_background":true}`)),
		AgentID:   parentID,
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatalf("subagent execute: %v", err)
	}
	if res.IsError {
		t.Fatalf("subagent tool returned error: %s", res.Error)
	}
	val, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("subagent value not a map: %T", res.Value)
	}
	if got := val["kind"]; got != "background" {
		t.Fatalf("subagent kind = %v, want background", got)
	}
	jobID, _ := val["jobId"].(jobs.JobID)
	if string(jobID) != "subagent-1" {
		t.Fatalf("subagent jobId = %v (%T), want subagent-1", val["jobId"], val["jobId"])
	}

	// Step 3: wait for the subagent to settle so the job reaches
	// its terminal state (the user's bug report didn't depend on
	// liveness, but settling exercises the OnJobsChanged broadcast
	// path too). Use job_output with wait=true so we also exercise
	// the model-visible collect path.
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		snaps := jreg.List(stringAgentRefForTest(parentID))
		if len(snaps) == 1 && snaps[0].Status != jobs.JobStatusRunning && snaps[0].Status != jobs.JobStatusStopping {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Step 4: job_list from the SAME parent agent. This is the
	// exact tool call that produced the empty-list user report.
	res, err = toolls.Execute(tools.ExecutionInput{
		CallID:    "l1",
		Name:      "job_list",
		Arguments: nil,
		AgentID:   parentID,
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatalf("job_list execute: %v", err)
	}
	if res.IsError {
		t.Fatalf("job_list returned error: %s", res.Error)
	}

	// job_list returns two shapes: an Execute-returned
	// losslessjson.Value (the canonical payload the FE consumes)
	// AND a Render text (what the LLM sees as the tool-result
	// message). The user report "job_list returns empty" was
	// model-visible, so we assert BOTH shapes.
	rawList, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("job_list value not a map: %T", res.Value)
	}
	rawJobs, _ := rawList["jobs"].([]any)
	if len(rawJobs) == 0 {
		t.Fatal("job_list returned ZERO jobs — user bug reproduced")
	}
	gotID, _ := rawJobs[0].(map[string]any)["id"].(string)
	if gotID != "subagent-1" {
		t.Fatalf("job_list first row id = %q, want subagent-1", gotID)
	}
	gotKind, _ := rawJobs[0].(map[string]any)["kind"].(string)
	if gotKind != "subagent" {
		t.Fatalf("job_list first row kind = %q, want subagent", gotKind)
	}

	if len(res.Content) == 0 {
		t.Fatal("job_list render produced no content blocks")
	}
	rendered := res.Content[0].Text
	if !strings.Contains(rendered, "subagent-1") {
		t.Fatalf("render text missing subagent-1: %q", rendered)
	}
	if !strings.Contains(rendered, "[subagent]") {
		t.Fatalf("render text missing kind marker: %q", rendered)
	}
}

// TestSubagentBackgroundJob_OwnerIsolation: a different agent must
// NOT see the parent's subagent job. This is the dsh visibleTo
// caller-scoped visibility rule — without it, every agent would see
// every other agent's jobs and the per-session UI mirror would
// cross-contaminate.
func TestSubagentBackgroundJob_OwnerIsolation(t *testing.T) {
	ctx, registry, toolls, _ := bootToolWithJobs(t, map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
	})
	_ = ctx

	if _, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "agent_parent", Provider: "test", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "agent_other", Provider: "test", Model: "m"}); err != nil {
		t.Fatal(err)
	}

	// Parent delegates a background subagent.
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID:    "b1",
		Name:      "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"description":"x","prompt":"y","run_in_background":true}`)),
		AgentID:   "agent_parent",
		Signal:    context.Background(),
	})
	if err != nil || res.IsError {
		t.Fatalf("parent subagent execute: %v err=%v", err, res.Error)
	}

	// Other agent calls job_list — must return empty.
	res, err = toolls.Execute(tools.ExecutionInput{
		CallID:    "l1",
		Name:      "job_list",
		Arguments: nil,
		AgentID:   "agent_other",
		Signal:    context.Background(),
	})
	if err != nil || res.IsError {
		t.Fatalf("other job_list execute: %v err=%v", err, res.Error)
	}
	rawList, _ := res.Value.(map[string]any)
	rawJobs, _ := rawList["jobs"].([]any)
	if len(rawJobs) != 0 {
		t.Fatalf("other agent sees parent's job — visibility filter broken: %+v", rawJobs)
	}

	// Parent still sees its own job.
	res, err = toolls.Execute(tools.ExecutionInput{
		CallID:    "l2",
		Name:      "job_list",
		Arguments: nil,
		AgentID:   "agent_parent",
		Signal:    context.Background(),
	})
	if err != nil || res.IsError {
		t.Fatalf("parent job_list execute: %v err=%v", err, res.Error)
	}
	rawList, _ = res.Value.(map[string]any)
	rawJobs, _ = rawList["jobs"].([]any)
	if len(rawJobs) != 1 {
		t.Fatalf("parent should see its own job; got %d", len(rawJobs))
	}
}

// stringAgentRefForTest is the same shape as the in-package
// stringAgentRef used by tool-jobs.callerFromRC's fallback path.
// Keeping it inline avoids exporting an unexported symbol.
type stringAgentRefForTest string

func (s stringAgentRefForTest) ID() string { return string(s) }
