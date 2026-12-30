// workflow-e2e is an end-to-end smoke test of the workflow + ralph tool
// stack on the offline llm-mock adapter: the real engine, goja runtime,
// in-process subagents and child agent loops, with no network.
//
// It asserts:
//  1. the workflowEngine service is provided and the ralph + workflow
//     tools are registered (guards boot wiring drift);
//  2. a trivial script settles completed with its value;
//  3. the workflow tool fans structured children out concurrently with
//     parallel() and returns their real values.
//
// Usage:
//
//	go run ./cmd/workflow-e2e   # exit code 0 on success
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/subagent"
	subagentinprocess "go-harness/core/subagent-inprocess"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	wf "go-harness/core/workflow"
	workflowruntime "go-harness/core/workflow-runtime"
	workflowworker "go-harness/core/workflow-worker"
	toolralph "go-harness/interaction/tool-ralph"
	toolworkflow "go-harness/interaction/tool-workflow"
	"go-harness/llm/llm"
	mockadapter "go-harness/llm/llm-mock"
	"go-harness/util/losslessjson"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "workflow-e2e:", err)
		os.Exit(1)
	}
	fmt.Println("workflow-e2e: PASS")
}

type homeDir struct{ dir string }

func (h homeDir) SessionsDirPath() string { return h.dir }

func run() error {
	home, err := os.MkdirTemp("", "workflow-e2e-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(home) }()

	ctx := cordis.New()
	defer func() { _ = ctx.Dispose() }()
	if _, err := ctx.Provide("home", homeDir{dir: home}, nil); err != nil {
		return err
	}
	for _, m := range []struct {
		p   *cordis.Plugin
		cfg any
	}{
		{systemprompt.Plugin(), nil},
		{session.Plugin(), nil},
		{persistence.Plugin(), nil},
		{llm.Plugin(), nil},
		{mockadapter.Plugin(), nil},
		{tools.Plugin(), nil},
		{agent.Plugin(), nil},
		{agentloop.Plugin(), nil},
		{subagent.Plugin(), nil},
		{subagentinprocess.PluginSpawn(), nil},
		{wf.Plugin(), nil},
		{workflowworker.Plugin(), map[string]any{"maxConcurrentAgents": 3}},
		{workflowruntime.Plugin(), nil},
		{toolworkflow.Plugin(), map[string]any{"toolName": "workflow"}},
		{toolralph.Plugin(), nil},
	} {
		if _, err := ctx.Plugin(m.p, m.cfg); err != nil {
			return fmt.Errorf("mount %s: %w", m.p.Name, err)
		}
	}

	// 1. Wiring.
	engine, ok := cordis.GetAs[wf.WorkflowEngine](ctx, wf.ServiceName)
	if !ok {
		return fmt.Errorf("workflowEngine service not provided")
	}
	toolrt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	registered := map[string]bool{}
	for _, t := range toolrt.List() {
		registered[t.Name] = true
	}
	for _, name := range []string{"workflow", "ralph"} {
		if !registered[name] {
			return fmt.Errorf("%s tool not registered", name)
		}
	}

	// 2. Trivial script through the engine.
	trivial, err := engine.Start(wf.StartRequest{
		Script: `return 42`,
		Meta:   wf.WorkflowMeta{Name: "e2e-trivial", Description: "smoke test"},
		Signal: context.Background(),
	})
	if err != nil {
		return fmt.Errorf("engine.Start: %w", err)
	}
	res := trivial.Result()
	_ = trivial.Dispose()
	if n, ok := losslessjson.Int(res.Value); res.StopReason != wf.StopReasonCompleted || !ok || n != 42 {
		return fmt.Errorf("trivial workflow = %+v, want completed 42", res)
	}

	// 3. Structured fan-out through the model-facing tool. Each mock
	// child waits 500ms, then reports through structured_output.
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "e2e-parent", Provider: mockadapter.Provider, Model: "mock-1"})
	if err != nil {
		return err
	}
	callArgs, _ := json.Marshal(map[string]any{
		"meta": map[string]any{"name": "e2e-fanout", "description": "structured fan-out"},
		"args": map[string]any{"names": []string{"alpha", "beta", "gamma"}},
		"script": `const schema = {type: "object", required: ["name", "len"], properties: {name: {type: "string"}, len: {type: "number"}}};
const rows = await parallel(args.names.map(n => () =>
  agent("mockdelay 500 mocktool structured_output " + JSON.stringify({name: n, len: n.length}), {schema, label: n})));
return {rows, total: rows.reduce((a, r) => a + r.len, 0)};`,
	})
	begin := time.Now()
	out, err := toolrt.Execute(tools.ExecutionInput{
		CallID:    "wf-e2e",
		Name:      "workflow",
		Arguments: losslessjson.MustUnmarshal(callArgs),
		AgentID:   parent.ID(),
		Session:   parent.Session(),
		Signal:    context.Background(),
	})
	elapsed := time.Since(begin)
	if err != nil {
		return err
	}
	if out.IsError {
		return fmt.Errorf("workflow tool failed: %+v", out.Content)
	}
	result := out.Value.(map[string]any)["result"].(map[string]any)
	if total, _ := losslessjson.Int(result["total"]); total != len("alpha")+len("beta")+len("gamma") {
		return fmt.Errorf("fan-out result = %#v", result)
	}
	for i, want := range []string{"alpha", "beta", "gamma"} {
		row, _ := result["rows"].([]any)[i].(map[string]any)
		if row["name"] != want {
			return fmt.Errorf("rows[%d] = %#v, want name %s", i, row, want)
		}
	}
	if elapsed > 1200*time.Millisecond {
		return fmt.Errorf("three 500ms children took %s: not concurrent", elapsed)
	}
	fmt.Printf("workflow-e2e: fan-out of 3 structured children settled in %s\n", elapsed.Round(time.Millisecond))
	return nil
}
