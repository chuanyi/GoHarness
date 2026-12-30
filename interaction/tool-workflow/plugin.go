// Package toolworkflow is the Go port of @deepseek-ai/dsh-tool-workflow:
// the model-facing `workflow` tool. The model supplies a JavaScript
// script that calls ctx.workflowEngine's API surface (agent,
// parallel, pipeline, phase, log); the runtime runs the script in a
// fresh *goja.Runtime and returns the script's terminal value.
//
// Wire shape mirrors dsh packages/interaction/tool-workflow/src/index.ts:
//   - parameters: { script, meta, args?, run_in_background? } (dsh v0.1.7)
//   - canonical value: { runId, agentsStarted, result }
//   - session events (log-only): tool-workflow/run-start, agent-start,
//     agent-end, run-end
//
// FE consumption: web-frontend/packages/client/ui-workflow-run/ is
// already in the rsync mirror — it consumes the 4 session events and
// the runId; we must produce identical shapes.
package toolworkflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	"go-harness/core/system-prompt"
	"go-harness/core/tools"
	wf "go-harness/core/workflow"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// PluginName is the cordis plugin name (matches loader.Register key
// in cordis.yml's `name: tool-workflow` entry).
const PluginName = "tool-workflow"

// workflowDescription is dsh tool-workflow DESCRIPTION (v0.1.7, verbatim):
// the script-authoring contract — hooks, their exact semantics, and the
// supported schema subset. Parameter-level rules live in the parameter
// descriptions.
var workflowDescription = "Run a JavaScript workflow script that orchestrates subagents at scale. Use this for work that fans out across many independent pieces — an audit over many files, a migration, multi-angle research, adversarial verification of findings — where you write the orchestration as a script instead of delegating turn by turn.\n\nScript-body hooks:\n- " + "`" + "agent(prompt, opts?): Promise<any>" + "`" + " — run one subagent to completion. Without " + "`" + "opts.schema" + "`" + " it resolves to the child's final text; with " + "`" + "opts.schema" + "`" + " (an object-rooted JSON Schema using ONLY type/properties/required/additionalProperties/items/enum/const/oneOf) it resolves to the validated object. Resolves " + "`" + "null" + "`" + " when the child fails (filter with " + "`" + ".filter(Boolean)" + "`" + "). Other opts: " + "`" + "label" + "`" + " (display), " + "`" + "phase" + "`" + " (progress group), and independent " + "`" + "provider" + "`" + "/" + "`" + "model" + "`" + " LLM target overrides.\n- " + "`" + "pipeline(items, ...stages): Promise<any[]>" + "`" + " — run each item through the stages independently with NO barrier between stages (prefer this for multi-stage work). Each stage receives " + "`" + "(prev, item, index)" + "`" + ". A stage throw drops that ITEM to " + "`" + "null" + "`" + " and skips its remaining stages.\n- " + "`" + "parallel(thunks): Promise<any[]>" + "`" + " — run zero-argument functions concurrently and await ALL of them (a barrier; use only when a stage genuinely needs every prior result together). A throwing thunk resolves to " + "`" + "null" + "`" + ".\n- " + "`" + "phase(title)" + "`" + " — start a progress phase; " + "`" + "log(message)" + "`" + " — narrate progress; " + "`" + "args" + "`" + " — the tool call's " + "`" + "args" + "`" + " input, verbatim.\n\nMisused hooks (bad arguments, unknown options, unsupported schemas, tripped caps) end the whole script instead of producing " + "`" + "null" + "`" + ". The script has no filesystem, network, timer, or Node.js APIs; the agents do the work."

// workflowParams mirrors the dsh v0.1.7 tool-workflow parameter schema
// (script / meta / args, plus run_in_background when enabled).
func workflowParams(enableRunInBackground bool) losslessjson.Value {
	v := losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{
			"script":{
				"type":"string",
				"description":"The plain JavaScript body, not TypeScript and without an ` + "`export const meta`" + ` statement; top-level await is allowed. End with ` + "`return <value>`" + `; the JSON-serializable value is this tool's result."
			},
			"meta":{
				"type":"object",
				"additionalProperties":true,
				"description":"The workflow identity as plain JSON, not code.",
				"properties":{
					"name":        {"type":"string","description":"Short kebab-case workflow name."},
					"description": {"type":"string","description":"One-line description of what the workflow does."},
					"whenToUse":   {"type":"string","description":"Optional guidance on when this workflow applies."},
					"phases":{
						"type":"array",
						"description":"Optional phase declarations matched by phase() calls.",
						"items":{
							"type":"object",
							"additionalProperties":true,
							"properties":{
								"title":    {"type":"string","description":"The phase title phase() calls match by exact string."},
								"detail":   {"type":"string","description":"Optional one-line description of the phase."},
								"provider": {"type":"string","description":"Optional provider override this phase is expected to use."},
								"model":    {"type":"string","description":"Optional model override this phase is expected to use."}
							},
							"required":["title"]
						}
					}
				},
				"required":["name","description"]
			},
			"args":{
				"type":"object",
				"additionalProperties":true,
				"description":"Optional JSON input exposed to the script as the ` + "`args`" + ` global (wrap a bare list as a field, e.g. {\"files\": [...]})."
			}
		},
		"required":["script","meta"]
	}`))
	if enableRunInBackground {
		props := v.(map[string]any)["properties"].(map[string]any)
		props["run_in_background"] = map[string]any{
			"type":        "boolean",
			"description": "Run as a background job: return a job id immediately instead of waiting; the return value arrives with the completion notice.",
		}
	}
	return v
}

// Config is the per-plugin deployment config (matches dsh
// tool-workflow/src/index.ts:31-37). Wired via Apply()'s config
// argument in cordis.yml.
type Config struct {
	ToolName       string
	MaxResultChars int
	// EnableRunInBackground exposes run_in_background (dsh default true);
	// disabled calls are also rejected.
	EnableRunInBackground *bool
}

// ResolvedConfig applies defaults — dsh defaults: toolName="workflow",
// maxResultChars=50000, enableRunInBackground=true.
type ResolvedConfig struct {
	ToolName              string
	MaxResultChars        int
	EnableRunInBackground bool
}

func resolveConfig(raw any) ResolvedConfig {
	cfg := ResolvedConfig{ToolName: "workflow", MaxResultChars: 50000, EnableRunInBackground: true}
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["enableRunInBackground"].(bool); ok {
			cfg.EnableRunInBackground = v
		}
		if v, ok := m["toolName"].(string); ok && v != "" {
			cfg.ToolName = v
		}
		if v, ok := m["maxResultChars"].(int); ok && v > 0 {
			cfg.MaxResultChars = v
		} else if v, ok := m["maxResultChars"].(float64); ok && v > 0 {
			cfg.MaxResultChars = int(v)
		}
	}
	return cfg
}

func init() { loader.Register(PluginName, Plugin()) }

// Plugin wires the workflow tool into the tools runtime.
//
// Inject list pulls in `tools` (gate), `workflowEngine` (the seam
// the tool delegates to), and `systemPrompt` (for the tool's own
// prompt section). Recorder listeners install during Apply.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools", "workflowEngine", "systemPrompt"},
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
			sp, _ := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if sp != nil {
				_, _ = sp.Section("tool:"+cfg.ToolName, workflowGuidance(cfg.ToolName))
			}
			rec := newRecorder()
			installRecorderListeners(ctx, rec)
			mirror := newRecordMirror()
			mirror.install(ctx)
			t := &workflowTool{ctx: ctx, cfg: cfg, engine: engine, rec: rec, mirror: mirror}
			_, err := toolrt.Register(&tools.ToolDefinition{
				Name:        cfg.ToolName,
				Description: workflowDescription,
				Parameters:  workflowParams(cfg.EnableRunInBackground),
				Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					return t.execute(args, rc)
				},
				Render: func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
					return renderValue(args, value, cfg.MaxResultChars)
				},
			})
			return err
		},
	}
}

// workflowGuidance is the tool's prompt section text (dsh v0.1.7
// tool-workflow section, verbatim with the configured tool name). Go has no
// getSectionOrder API (CLAUDE.md §3): registration order is assembly order.
func workflowGuidance(toolName string) string {
	return "Use the " + toolName + " tool ONLY when the user explicitly asks for a workflow or for large multi-agent orchestration: " +
		"you write a JavaScript script (the tool description documents the exact format) that fans work out across many subagents " +
		"with phases and structured results. For one or two delegations, prefer plain subagent calls."
}

// workflowTool carries the plugin's collaborators for one registration.
type workflowTool struct {
	ctx    *cordis.Context
	cfg    ResolvedConfig
	engine wf.WorkflowEngine
	rec    *recorder
	mirror *recordMirror
}

// execute implements the tool body (dsh tool-workflow execute): the
// calling agent is the run's parent; run_in_background registers the
// run as an owned job, otherwise the call waits and a non-completed
// stop reason becomes a tool error. run-end is recorded after Dispose.
func (t *workflowTool) execute(args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	script, _ := stringField(args, "script")
	if script == "" {
		return nil, fmt.Errorf("workflow tool requires non-empty script")
	}
	argsMap, _ := args.(map[string]any)
	metaRaw := fieldOrNil(argsMap, "meta")
	if metaRaw == nil {
		return nil, fmt.Errorf("workflow tool requires meta object")
	}
	parent := t.callingAgent(rc)
	if parent == nil {
		// The loop sets the agent for every model-driven call; a non-agent
		// caller has no parent to attribute the children to.
		return nil, fmt.Errorf("workflow tool requires a calling agent (exec.agent was undefined)")
	}
	req := wf.StartRequest{
		Script: script,
		Meta:   parseMeta(metaRaw),
		Args:   fieldOrNil(argsMap, "args"),
		Parent: parent,
	}
	// Record run events for top-level tool calls only (dsh gates on
	// exec.parent === undefined).
	recordsRun := rc.Session != nil
	// WorkerRun may publish child events before Start returns.
	if recordsRun {
		name := req.Meta.Name
		req.OnIssued = func(id wf.WorkflowRunId) { t.rec.recordStart(rc.Session, runStartData{RunID: string(id), Name: name}) }
	}
	if bg, _ := fieldOrNil(argsMap, "run_in_background").(bool); bg {
		if !t.cfg.EnableRunInBackground {
			return nil, fmt.Errorf("run_in_background is disabled for this tool")
		}
		return t.startBackground(req, parent, rc, recordsRun)
	}

	req.Signal = rc.Signal
	run, err := t.engine.Start(req)
	if err != nil {
		return nil, err
	}
	result := run.Result()
	_ = run.Dispose()
	if recordsRun {
		t.rec.recordFinish(rc.Session, runEndData{RunID: string(run.ID()), StopReason: result.StopReason})
	}
	if msg := stopReasonError(result); msg != "" {
		return nil, fmt.Errorf("%s", msg)
	}
	return map[string]any{
		"kind":          "foreground",
		"runId":         string(run.ID()),
		"agentsStarted": result.AgentsStarted,
		"result":        result.Value,
	}, nil
}

// callingAgent resolves the live agent behind the tool call.
func (t *workflowTool) callingAgent(rc tools.RunContext) agent.Agent {
	if rc.AgentID == "" {
		return nil
	}
	agents, ok := cordis.GetAs[*agent.AgentRegistry](t.ctx, "agents")
	if !ok {
		return nil
	}
	a, _ := agents.Get(rc.AgentID)
	return a
}

// startBackground registers the run as a job owned by the calling agent
// (dsh startBackgroundRun). The engine run starts inside the job starter
// with no tool-step signal — a registry kill or owner teardown is what
// cancels it — and its settlement is the job's settlement. A synchronous
// engine rejection registers nothing.
func (t *workflowTool) startBackground(req wf.StartRequest, parent agent.Agent, rc tools.RunContext, recordsRun bool) (losslessjson.Value, error) {
	registry, ok := cordis.GetAs[jobs.JobRegistry](t.ctx, jobs.ServiceName)
	if !ok {
		return nil, fmt.Errorf("background jobs unavailable: load @deepseek-ai/dsh-jobs and @deepseek-ai/dsh-tool-jobs")
	}
	name := req.Meta.Name
	var run wf.WorkflowRun
	jobID, err := registry.Start(jobs.JobStart{
		Kind:  jobKindWorkflow,
		Label: name,
		Owner: parent,
		Run: func(job jobs.JobHandle) jobs.JobHooks {
			onIssued := req.OnIssued
			req.OnIssued = func(id wf.WorkflowRunId) {
				t.mirror.start(id, job)
				if onIssued != nil {
					onIssued(id)
				}
			}
			started, err := t.engine.Start(req)
			if err != nil {
				return jobs.JobHooks{Err: err}
			}
			run = started
			done := make(chan jobs.JobOutcome, 1)
			go func() {
				result := run.Result()
				if err := run.Dispose(); err != nil {
					t.ctx.Logger().Warn("background workflow run dispose failed", "run", string(run.ID()), "error", err)
				}
				t.mirror.stop(run.ID())
				if recordsRun {
					t.rec.recordFinish(rc.Session, runEndData{RunID: string(run.ID()), StopReason: result.StopReason})
				}
				done <- jobOutcomeOf(result, name, t.cfg.MaxResultChars)
			}()
			return jobs.JobHooks{
				Done: done,
				Cancel: func(reason string) {
					if reason == "" {
						reason = "background workflow job killed"
					}
					run.Cancel(reason)
				},
			}
		},
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"kind": "background", "jobId": string(jobID), "runId": string(run.ID())}, nil
}

// jobKindWorkflow is the workflow job kind (dsh JobKindMap.workflow).
const jobKindWorkflow jobs.JobKind = "workflow"

// stopReasonError maps a non-completed stop reason to the tool error
// text (dsh stopReasonError); "" for a completed run.
func stopReasonError(result wf.WorkflowResult) string {
	switch result.StopReason {
	case wf.StopReasonCompleted:
		return ""
	case wf.StopReasonCancelled:
		if result.Error != "" {
			return fmt.Sprintf("workflow run was cancelled (%s)", result.Error) //nolint:misspell // dsh wire text
		}
		return "workflow run was cancelled" //nolint:misspell // dsh wire text
	case wf.StopReasonError:
		msg := result.Error
		if msg == "" {
			msg = "unknown error"
		}
		return "workflow run failed: " + msg
	default:
		return fmt.Sprintf("workflow run ended abnormally (%s)", result.StopReason)
	}
}

// jobOutcomeOf maps a settled background run onto the job outcome (dsh
// jobOutcomeOf): a completed run carries the rendered return value as the
// result; a canceled run leaves the detail to the registry's kill-reason
// merge; an errored run fails with the script's message.
func jobOutcomeOf(result wf.WorkflowResult, name string, maxChars int) jobs.JobOutcome {
	switch result.StopReason {
	case wf.StopReasonCompleted:
		return jobs.JobOutcome{
			Status: jobs.JobStatusCompleted,
			Detail: agentCount(result.AgentsStarted),
			Output: renderRunResult(name, result.AgentsStarted, result.Value, maxChars),
		}
	case wf.StopReasonCancelled:
		return jobs.JobOutcome{Status: jobs.JobStatusKilled}
	case wf.StopReasonError:
		detail := result.Error
		if detail == "" {
			detail = "unknown error"
		}
		return jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: detail}
	default:
		return jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: fmt.Sprintf("workflow run ended abnormally (%s)", result.StopReason)}
	}
}

func agentCount(n int) string {
	if n == 1 {
		return "1 agent"
	}
	return fmt.Sprintf("%d agents", n)
}

// renderRunResult renders the run's outcome text (dsh renderResult): the
// meta name, agent count and the JSON value indented by two, capped at
// maxChars with a truncation notice.
func renderRunResult(name string, agentsStarted int, value any, maxChars int) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	rendered := "null"
	if err := enc.Encode(value); err == nil {
		rendered = string(bytes.TrimRight(buf.Bytes(), "\n"))
	}
	if n := utf8.RuneCountInString(rendered); maxChars > 0 && n > maxChars {
		rendered = fmt.Sprintf("%s\n… [truncated: %d more characters]", string([]rune(rendered)[:maxChars]), n-maxChars)
	}
	return fmt.Sprintf("workflow %q completed (%s).\nReturn value:\n%s", name, agentCount(agentsStarted), rendered)
}

// parseMeta validates + copies the meta payload. The engine's
// ValidateMeta already enforces the shape; this is just structural
// massaging.
func parseMeta(raw any) wf.WorkflowMeta {
	meta := wf.WorkflowMeta{}
	if v, ok := stringField(raw, "name"); ok {
		meta.Name = v
	}
	if v, ok := stringField(raw, "description"); ok {
		meta.Description = v
	}
	if v, ok := stringField(raw, "whenToUse"); ok {
		meta.WhenToUse = v
	}
	if phasesRaw := fieldOrNil(raw, "phases"); phasesRaw != nil {
		if phases, ok := phasesRaw.([]any); ok {
			meta.Phases = make([]wf.WorkflowPhase, 0, len(phases))
			for _, rawP := range phases {
				p := wf.WorkflowPhase{}
				if v, ok := stringField(rawP, "title"); ok {
					p.Title = v
				}
				if v, ok := stringField(rawP, "detail"); ok {
					p.Detail = v
				}
				if v, ok := stringField(rawP, "provider"); ok {
					p.Provider = v
				}
				if v, ok := stringField(rawP, "model"); ok {
					p.Model = v
				}
				meta.Phases = append(meta.Phases, p)
			}
		}
	}
	return meta
}

// stringField reads a string field from a map[string]any.
func stringField(m any, key string) (string, bool) {
	mm, ok := m.(map[string]any)
	if !ok {
		return "", false
	}
	v, ok := mm[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// fieldOrNil reads any field from a map; returns nil if absent.
func fieldOrNil(m any, key string) any {
	mm, ok := m.(map[string]any)
	if !ok {
		return nil
	}
	v, ok := mm[key]
	if !ok {
		return nil
	}
	return v
}

// renderValue is the model-facing rendering (dsh output.render): a
// background start names its job; a foreground run renders its value.
func renderValue(args, value losslessjson.Value, maxChars int) ([]llm.ContentBlock, error) {
	v, _ := value.(map[string]any)
	name := ""
	if meta := fieldOrNil(args, "meta"); meta != nil {
		name, _ = stringField(meta, "name")
	}
	if kind, _ := v["kind"].(string); kind == "background" {
		jobID, _ := v["jobId"].(string)
		return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf(
			"workflow %q started in the background as job %s. Its return value arrives with the completion notice; check on it with job_output, stop it with job_kill.",
			name, jobID))}, nil
	}
	agents := 0
	switch n := v["agentsStarted"].(type) {
	case int:
		agents = n
	case json.Number:
		if i, err := n.Int64(); err == nil {
			agents = int(i)
		}
	case float64:
		agents = int(n)
	}
	return []llm.ContentBlock{llm.NewTextBlock(renderRunResult(name, agents, v["result"], maxChars))}, nil
}
