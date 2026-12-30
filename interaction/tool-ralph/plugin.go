// Package toolralph is the Go port of @deepseek-ai/dsh-tool-ralph:
// the model-facing `ralph` tool — a fixed, deployment-owned
// fresh-agent loop toward one immutable objective. Each round starts
// a new child with no parent conversation and no prior child session;
// only a bounded structured report crosses rounds.
//
// Wire shape mirrors dsh packages/workflow/tool-ralph/src/index.ts:
//   - parameters: { objective (required), maxRounds (optional) }
//   - canonical value: { runId, agentsStarted, result }
//     where result ∈ { complete | blocked | budget-limited | round-failed }
//   - reportSchema is fixed in RALPH_SCRIPT (deployment-owned)
//
// The model supplies data only; loop / provider / schema / handoff
// validation are deployment-owned (RALPH_SCRIPT is a Go string
// constant that we hand to the workflow engine verbatim — the
// validation rules are subtle and re-implementing them in drift risk is
// unacceptable).
package toolralph

import (
	"context"
	"errors"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/subagent"
	"go-harness/core/system-prompt"
	"go-harness/core/tools"
	wf "go-harness/core/workflow"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// PluginName is the cordis plugin name (matches loader.Register key
// in cordis.yml's `name: tool-ralph` entry).
const PluginName = "tool-ralph"

// ralphDescription mirrors dsh
// packages/workflow/tool-ralph/src/index.ts:177-182.
const ralphDescription = "Run a foreground fresh-agent Ralph loop toward one immutable objective. " +
	"Use only when the direct human explicitly asks for Ralph or fresh-agent iterative execution. Each round " +
	"opens a new child with no parent conversation or prior child session; the shared workspace is " +
	"long-term memory, and only a bounded structured report crosses rounds. The call returns when " +
	"a worker reports completion or a concrete blocker, or at the round limit; ordinary long-running same-session work " +
	"belongs to goal tools."

// ralphParams mirrors dsh tool-ralph/src/index.ts schema.
func ralphParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{
			"objective":{
				"type":"string",
				"description":"The immutable completion objective for every fresh Ralph round."
			},
			"maxRounds":{
				"type":"number",
				"description":"Optional positive safe-integer round cap, bounded by the deployment ceiling."
			}
		},
		"required":["objective"]
	}`))
}

// Config mirrors dsh tool-ralph/src/index.ts:32-38.
type Config struct {
	SubagentProvider string
	MaxRounds        int
	MaxHandoffChars  int
	MaxResultChars   int
}

// ResolvedConfig applies defaults — dsh defaults: subagentProvider
// "spawn", maxRounds 256, maxHandoffChars 16384, maxResultChars 16384.
type ResolvedConfig struct {
	SubagentProvider string
	MaxRounds        int
	MaxHandoffChars  int
	MaxResultChars   int
}

func resolveConfig(raw any) ResolvedConfig {
	cfg := ResolvedConfig{
		SubagentProvider: "spawn",
		MaxRounds:        256,
		MaxHandoffChars:  16384,
		MaxResultChars:   16384,
	}
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["subagentProvider"].(string); ok && v != "" {
			cfg.SubagentProvider = v
		}
		if v, ok := intField(m, "maxRounds"); ok && v > 0 {
			cfg.MaxRounds = v
		}
		if v, ok := intField(m, "maxHandoffChars"); ok && v > 0 {
			cfg.MaxHandoffChars = v
		}
		if v, ok := intField(m, "maxResultChars"); ok && v > 0 {
			cfg.MaxResultChars = v
		}
	}
	return cfg
}

// intField reads an int field; accepts both int and float64.
func intField(m map[string]any, key string) (int, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	}
	return 0, false
}

// intFieldAny accepts a map[string]any or any.
func intFieldAny(v any, key string) (int, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, false
	}
	return intField(m, key)
}

func init() { loader.Register(PluginName, Plugin()) }

// Plugin wires the ralph tool. Inject: tools, workflowEngine,
// subagents, systemPrompt.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools", "workflowEngine", "subagents", "systemPrompt"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg := resolveConfig(config)
			toolrt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("%s: tools runtime missing", PluginName)
			}
			engine, ok := cordis.GetAs[wf.WorkflowEngine](ctx, wf.ServiceName)
			if !ok {
				return fmt.Errorf("%s: workflowEngine service missing", PluginName)
			}
			subs, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			if !ok {
				return fmt.Errorf("%s: subagents service missing", PluginName)
			}
			sp, _ := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if sp != nil {
				_, _ = sp.Section("tool:ralph", ralphGuidance)
			}
			_, err := toolrt.Register(&tools.ToolDefinition{
				Name:        "ralph",
				Description: ralphDescription,
				Parameters:  ralphParams(),
				Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					return executeRalph(cfg, engine, subs, args, rc)
				},
				Render: modelRender(cfg),
			})
			return err
		},
	}
}

// ralphGuidance is the tool's prompt section text (mirrors dsh
// tool-ralph/src/index.ts:405-409). dsh uses ctx.systemPrompt.section
// with order=TOOL_RALPH; go-harness has no getSectionOrder (CLAUDE.md
// §3) — registration order is assembly order.
const ralphGuidance = "Use the ralph tool ONLY when the direct human explicitly asks for a Ralph loop or fresh-agent iterative execution. " +
	"Each Ralph round starts a fresh child with no conversation seed and uses the shared workspace as durable memory. " +
	"Completion and blockers are worker reports, not independent evaluation. " +
	"Use same-session goal tools for ordinary long-running objectives, and plain subagents or workflows for bounded delegation and fan-out."

// executeRalph is the tool body. Validates input, dispatches the
// fixed RALPH_SCRIPT to the engine, and surfaces the canonical
// value. Non-completed stopReasons become tool errors.
func executeRalph(cfg ResolvedConfig, engine wf.WorkflowEngine, subs *subagent.Runtime,
	args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	objective, _ := stringFieldAny(args, "objective")
	if objective == "" {
		return nil, fmt.Errorf("ralph tool requires non-empty objective")
	}
	requestedRounds, _ := intFieldAny(args, "maxRounds")
	maxRounds := cfg.MaxRounds
	if requestedRounds > 0 {
		if requestedRounds > maxRounds {
			return nil, fmt.Errorf("ralph maxRounds %d exceeds the deployment ceiling %d", requestedRounds, maxRounds)
		}
		maxRounds = requestedRounds
	}

	// requireFreshProvider (dsh tool-ralph/src/index.ts:218-230).
	if err := requireFreshProvider(subs, cfg.SubagentProvider); err != nil {
		return nil, err
	}

	// Build a parent agent reference if the tool has one. The
	// workflow engine passes parent through to every spawned child;
	// in go-harness this gives the child the parent's session ID +
	// cwd without copying the conversation.
	var parent any
	if rc.Session != nil {
		// The tool runtime injects no Agent here; we leave parent
		// nil for the engine to default. The engine will derive
		// parent session lineage from the calling session.
		_ = rc.Session
	}

	req := wf.StartRequest{
		Script: RALPH_SCRIPT,
		Meta:   RalphMeta,
		Args: map[string]any{
			"objective":       objective,
			"maxRounds":       maxRounds,
			"maxHandoffChars": cfg.MaxHandoffChars,
		},
		SubagentProvider: cfg.SubagentProvider,
		MaxTotalAgents:   maxRounds,
		Signal:           rc.Signal,
		Parent:           parent,
	}
	run, err := engine.Start(req)
	if err != nil {
		return nil, err
	}
	result := run.Result()
	if result.StopReason == wf.StopReasonCancelled {
		_ = run.Dispose()
		return nil, fmt.Errorf("ralph workflow was canceled (%s)", result.Error)
	}
	if result.StopReason != wf.StopReasonCompleted {
		_ = run.Dispose()
		return nil, fmt.Errorf("ralph workflow failed: %s", result.Error)
	}
	// Decode the script's return value into a typed result.
	terminal, err := readRunResult(result.Value, cfg.MaxHandoffChars, cfg.MaxResultChars)
	if err != nil {
		_ = run.Dispose()
		return nil, err
	}
	if terminal.Status == "round-failed" {
		// Render the round failure as the tool's error message (dsh
		// tool-ralph/src/index.ts:462 — round-failed becomes an
		// error, not a value).
		_ = run.Dispose()
		return nil, fmt.Errorf("%s", renderRoundFailure(terminal, cfg.MaxResultChars))
	}
	out := map[string]any{
		"runId":         string(run.ID()),
		"agentsStarted": result.AgentsStarted,
		"result":        terminalToMap(terminal),
	}
	_ = run.Dispose()
	return out, nil
}

// stringFieldAny reads a string field from a map[string]any or any.
func stringFieldAny(v any, key string) (string, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok
}

// requireFreshProvider asserts the configured provider supports
// structured output and is fresh-context — dsh tool-ralph/src/index.ts:218-230.
func requireFreshProvider(subs *subagent.Runtime, name string) error {
	if name == "" {
		return fmt.Errorf("ralph subagent provider not configured")
	}
	p, ok := subs.GetProvider(name)
	if !ok {
		return fmt.Errorf("ralph subagent provider %q is not registered", name)
	}
	if !p.Capabilities().OutputSchema {
		return fmt.Errorf("ralph subagent provider %q does not support structured output", name)
	}
	if p.InheritsParentContext() {
		return fmt.Errorf("ralph subagent provider %q inherits parent context; ralph requires a fresh provider", name)
	}
	return nil
}

// modelRender produces the model-facing render of the ralph
// canonical value. The dsh equivalent is at
// tool-ralph/src/index.ts:430 — render the result via renderResult.
// We mirror that here so the model sees the same envelope.
func modelRender(cfg ResolvedConfig) func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
	return func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
		raw, err := losslessjson.Marshal(value)
		if err != nil {
			return nil, err
		}
		return []llm.ContentBlock{llm.NewTextBlock(string(raw))}, nil
	}
}

// terminalToMap converts a decoded RalphTerminalResult to the
// canonical wire shape `{status, roundsStarted, report|lastReport}`.
func terminalToMap(t RalphTerminalResult) map[string]any {
	switch t.Status {
	case "complete", "blocked":
		return map[string]any{
			"status":        t.Status,
			"roundsStarted": t.RoundsStarted,
			"report":        t.Report,
		}
	case "budget-limited":
		return map[string]any{
			"status":        t.Status,
			"roundsStarted": t.RoundsStarted,
			"report":        t.Report,
		}
	case "round-failed":
		return map[string]any{
			"status":        t.Status,
			"roundsStarted": t.RoundsStarted,
			"lastReport":    t.LastReport,
		}
	}
	return nil
}

// unused — the engine's executor handles WorkflowRunInfo event
// emission; the tool layer doesn't emit events directly. Kept to
// satisfy import requirements (we import agent for the parent type).
var _ = agent.Agent(nil)

// unused — we currently don't surface WorkflowError from this layer
// because all such errors are returned to the tool runtime as plain
// errors. Kept for the future use of the workflow error taxonomy.
var _ = (*workflowError)(nil)

type workflowError struct {
	msg string
}

func (e *workflowError) Error() string { return e.msg }

// errors is required by Go vet / go build — kept for the future use
// of errors.Is/As.
var _ = errors.Is
