// Package toolsubagent is the Go port of @deepseek-ai/dsh-tool-subagent:
// model-facing delegation through one configured ctx.subagents provider.
// Provider lifecycle controls tool registration and context-sensitive
// schema wording. Foreground calls always dispose the run after
// collection; background policy is selected by configuration — one-shot
// calls hand the work to the jobs registry (jobs.JobKindSubagent;
// P1-5 Phase 1), while continuable calls use
// ctx.subagents.startContinuable().
package toolsubagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/subagent"
	subagentmodelselection "go-harness/core/subagent-model-selection"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// Prompt order after bounded delegation policy and before child reporting
// Config is the tool configuration (dsh tool-subagent Config).
type Config struct {
	// Provider is the ctx.subagents provider name to start runs on.
	Provider string
	// ToolName is the model-facing tool name (default "subagent"). Each
	// loaded instance must use a distinct name.
	ToolName string
	// ModelSelectionSettings opts the tool into the user-facing
	// "subagent-model-selection-settings" settings namespace (P1-23). When true,
	// the tool adds `provider`, `model`, `reasoning_effort` to the
	// schema, samples the live settings for top-level Sessions, inherits
	// the captured policy across subagent chains, and enforces the
	// allowlist on each delegation. When false, those fields are hidden
	// and any value supplied by the model is rejected at the JSON
	// boundary (dsh tool-subagent modelSelectionSettings).
	ModelSelectionSettings bool
	// EnableRunInBackground exposes run_in_background (default true).
	EnableRunInBackground bool
	// BackgroundMode is the background execution policy (default
	// "one-shot"): "continuable" defaults calls to background, requires a
	// provider with the PrepareContinuable capability.
	BackgroundMode string
	// AgentOptions are applied to every child.
	AgentOptions *subagent.AgentOptionsOverrides
	// Persona is a per-child persona shadowing deployment:persona.
	Persona string
	// ToolFilter is applied to every child.
	ToolFilter *subagent.ToolFilter
	// MaxDepth is a non-negative integer or "provider-managed"; omitted
	// (nil) reads the live `subagent` maxDepth setting at each delegation
	// (dsh default 1).
	MaxDepth any // int | string
}

// providerWording is the model-facing wording from the provider's
// conversation-history descriptor (dsh providerWording, verbatim).
func providerWording(inheritsConversation bool) (description, promptDescription string) {
	if inheritsConversation {
		return "Delegate a task to a subagent that inherits this conversation: a child agent seeded with all " +
				"completed turns so far (it does not see the current in-flight turn). Use this when the subtask " +
				"builds on this conversation's context — a follow-up analysis, " +
				"a review, a continuation — without consuming this conversation's context for the work itself. " +
				"You receive its result, not its intermediate steps.",
			"The task for the subagent. It already sees this conversation's completed turns, so build on them " +
				"freely and state only what is new."
	}
	return "Delegate a self-contained task to a subagent (a separate agent that works in its own context) " +
			"to offload focused, independent work — research, a scoped " +
			"implementation, an analysis — so it does not consume this conversation's context. The subagent " +
			"returns its result, not its intermediate steps. Give it a " +
			"complete, standalone prompt: it does not see this conversation.",
		"The complete, self-contained task for the subagent. It does not share this " +
			"conversation's context, so include everything it needs."
}

// stopReasonError maps a non-completed stop reason to the tool's error
// headline (dsh stopReasonError, verbatim).
func stopReasonError(result subagent.Result) string {
	switch result.StopReason {
	case subagent.StopReasonCompleted:
		return ""
	case subagent.StopReasonAborted:
		return "subagent run was canceled"
	case subagent.StopReasonError:
		return "subagent run failed"
	case subagent.StopReasonMaxTokens:
		return "subagent run hit its token limit before finishing"
	case subagent.StopReasonRefusal:
		return "subagent declined the task"
	default:
		return fmt.Sprintf("subagent run ended abnormally (%s)", result.StopReason)
	}
}

// withPartialText appends the child's preserved partial answer to a
// stop-reason error (dsh withPartialText).
func withPartialText(headline string, output []llm.ContentBlock) string {
	var texts []string
	for _, b := range output {
		if b.Type == llm.BlockText {
			texts = append(texts, b.Text)
		}
	}
	text := strings.Join(texts, "")
	if text == "" {
		return headline
	}
	return headline + "\nPartial output before the run ended:\n" + text
}

// settleForegroundRun collects and releases one foreground run without
// letting disposal replace an independent result failure (dsh
// settleForegroundRun).
func settleForegroundRun(run *subagent.Run) (losslessjson.Value, error) {
	result := run.Result()
	var execErr error
	var value losslessjson.Value
	if err := stopReasonError(result); err != "" {
		execErr = fmt.Errorf("%s", withPartialText(err, result.Output))
	} else {
		value = map[string]any{
			"kind":   "foreground",
			"runId":  run.ID,
			"output": contentBlocksValue(result.Output),
		}
	}
	disposeErr := run.Dispose()
	if execErr != nil {
		if disposeErr != nil {
			return nil, fmt.Errorf("subagent run failed: %v; dispose failed: %v", execErr, disposeErr)
		}
		return nil, execErr
	}
	if disposeErr != nil {
		return nil, disposeErr
	}
	return value, nil
}

// contentBlocksValue renders content blocks as their wire array.
func contentBlocksValue(blocks []llm.ContentBlock) losslessjson.Value {
	raw, err := json.Marshal(blocks)
	if err != nil {
		return []any{}
	}
	v, err := losslessjson.Unmarshal(raw)
	if err != nil {
		return []any{}
	}
	return v
}

// outputValueText renders text blocks from the canonical JSON block array
// (dsh outputValueText).
func outputValueText(values losslessjson.Value) string {
	arr, ok := values.([]any)
	if !ok {
		return ""
	}
	var out []string
	for _, v := range arr {
		rec, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if rec["type"] != "text" {
			continue
		}
		if text, ok := rec["text"].(string); ok {
			out = append(out, text)
		}
	}
	return strings.Join(out, "")
}

// mountState tracks the tool + prompt-section registration of one
// provider appearance.
type mountState struct {
	disposeTool    func()
	disposeSection func()
}

// Plugin builds the delegation tool plugin (dsh tool-subagent, one loaded
// instance per provider/toolName pair).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-subagent",
		Inject: []string{"tools", "subagents", "systemPrompt"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			// Direct-apply 校验（dsh apply() 的 load 校验）。
			if md, ok := cfg.MaxDepth.(int); ok {
				if err := subagent.AssertMaxDepth(&md); err != nil {
					return err
				}
			} else if s, ok := cfg.MaxDepth.(string); ok && s != "provider-managed" {
				return fmt.Errorf("tool-subagent: maxDepth must be a non-negative integer or 'provider-managed'")
			}
			if cfg.ToolFilter != nil && len(cfg.ToolFilter.Allow) == 0 && len(cfg.ToolFilter.Deny) == 0 {
				return fmt.Errorf("tool-subagent: `toolFilter` is configured but names neither `allow` nor `deny` — remove the key or fill the filter")
			}
			backgroundEnabled := cfg.EnableRunInBackground
			continuable := cfg.BackgroundMode == "continuable"
			toolName := cfg.ToolName
			if toolName == "" {
				toolName = "subagent"
			}

			toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("tool-subagent: tools service missing")
			}
			subs, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			if !ok {
				return fmt.Errorf("tool-subagent: subagents service missing")
			}
			prompt, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if !ok {
				return fmt.Errorf("tool-subagent: systemPrompt service missing")
			}

			// Phase B: the model-selection service is optional. When the
			// tool config does not opt in (modelSelectionSettings:false)
			// we never read it; when it does opt in we require the
			// service to be mounted (dsh fail-loud: "tool-subagent:
			// `modelSelectionSettings` requires @deepseek-ai/dsh-tool-
			// subagent/model-selection-settings").
			if cfg.ModelSelectionSettings {
				if _, ok := cordis.GetAs[*subagentmodelselection.Service](ctx, subagentmodelselection.ServiceName); !ok {
					return fmt.Errorf(
						"tool-subagent: `modelSelectionSettings` requires the " +
							"`subagent-model-selection-settings` plugin in the Host scope",
					)
				}
			}

			var (
				stateMu    sync.Mutex
				state      *mountState
				disposeOn  func()
				disposeOff func()
			)

			mount := func(provider subagent.Provider) error {
				// 数值 maxDepth 而 provider 无法执行 → 挂载即失败（最早
				// 的能力已知点）。
				if subs.ResolveMaxDepth(cfg.MaxDepth) != nil && !provider.Capabilities().DepthLimit {
					return fmt.Errorf("tool-subagent: provider %q cannot enforce maxDepth (no depthLimit capability) — "+
						"set maxDepth: 'provider-managed' to leave the recursion budget to the provider", provider.Name())
				}
				wordingDesc, wordingPrompt := providerWording(provider.InheritsParentContext())
				if continuable {
					if _, capable := provider.(subagent.ContinuableProvider); !capable {
						return fmt.Errorf("tool-subagent: provider %q does not support `backgroundMode: continuable`", provider.Name())
					}
				}
				description := wordingDesc
				if backgroundEnabled {
					if continuable {
						// dsh 0.1.7 wording: the completion notice is the
						// continuation service's own behavior.
						description += " It runs in the background by default and returns a subagent id you can continue with `send_message`; you are notified when the run settles."
					} else {
						description += " This call waits for the result by default."
					}
				} else {
					description += " This call waits for the subagent and returns its result."
				}

				// dsh defineTool 生成的线缆 schema：根必须是
				// type:"object"（DeepSeek 端点拒绝其它根类型）。
				parameters := map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": map[string]any{
							"type":        "string",
							"description": "A short (3-5 word) description of the delegated task, for display.",
						},
						"prompt": map[string]any{
							"type":        "string",
							"description": wordingPrompt,
						},
					},
					"required": []any{"description", "prompt"},
				}
				if backgroundEnabled {
					// dsh 0.1.7 run_in_background wording.
					rb := "Run as a background job and return its id (collect with job_output, stop with job_kill). Defaults to false."
					if continuable {
						rb = "Defaults to true. Set false only when your next action depends on the result."
					}
					parameters["properties"].(map[string]any)["run_in_background"] = map[string]any{"type": "boolean", "description": rb}
				}
				// Model selection (dsh modelSelectionSettings): a Session
				// whose route policy is on sees the three route fields and
				// the choice guidance; every other Session sees the plain
				// schema. Non-empty values are validated against the
				// Session's captured allowlist at execute time.
				var schemaFor func(agentID string) *llm.ToolSchema
				if cfg.ModelSelectionSettings {
					selection := routeSelectionSchema(description, parameters, provider.InheritsParentContext())
					schemaFor = func(agentID string) *llm.ToolSchema {
						if agentSelectionPolicy(ctx, agentID) == nil {
							return nil
						}
						return selection
					}
				}

				disposeTool, err := toolls.Register(&tools.ToolDefinition{
					Name:        toolName,
					Description: description,
					Parameters:  mustValue(parameters),
					SchemaFor:   schemaFor,
					Execute: func(signal context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
						return execute(ctx, subs, cfg, backgroundEnabled, continuable, toolName, args, rc, signal)
					},
					Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
						rec, _ := value.(map[string]any)
						kind, _ := rec["kind"].(string)
						switch kind {
						case "background":
							id := str(rec["jobId"])
							if jid, ok := rec["jobId"].(jobs.JobID); ok {
								id = string(jid)
							}
							return []llm.ContentBlock{llm.NewTextBlock("started background subagent task " + id)}, nil
						case "continuable":
							return []llm.ContentBlock{llm.NewTextBlock("started subagent " + str(rec["subagentId"]))}, nil
						default:
							return []llm.ContentBlock{llm.NewTextBlock(outputValueText(rec["output"]))}, nil
						}
					},
				})
				if err != nil {
					return err
				}
				if cfg.ModelSelectionSettings {
					// dsh registers list_subagent_models in each Session
					// whose route policy is on; here one definition is
					// narrowed to those agents.
					disposeList, err := registerListSubagentModels(ctx, toolls)
					if err != nil {
						disposeTool()
						return err
					}
					inner := disposeTool
					disposeTool = func() { inner(); disposeList() }
				}
				var disposeSection func()
				if backgroundEnabled && continuable {
					disposeSection, err = prompt.Section("tool:"+toolName,
						fmt.Sprintf("Start independent %s delegations together in one assistant message and continue useful work while they run.", toolName))
					if err != nil {
						disposeTool()
						return err
					}
				}
				stateMu.Lock()
				state = &mountState{disposeTool: disposeTool, disposeSection: disposeSection}
				stateMu.Unlock()
				return nil
			}

			unmount := func() {
				stateMu.Lock()
				st := state
				state = nil
				stateMu.Unlock()
				if st == nil {
					return
				}
				st.disposeTool()
				if st.disposeSection != nil {
					st.disposeSection()
				}
			}

			// 先注册监听器再查现有 provider（不漏同步变化）。
			disposeOn, _ = cordis.On(ctx, subagent.ProviderAdded, func(p subagent.Provider) {
				if p.Name() != cfg.Provider {
					return
				}
				stateMu.Lock()
				mounted := state != nil
				stateMu.Unlock()
				if mounted {
					return
				}
				if err := mount(p); err != nil {
					ctx.Logger().Warn("tool-subagent mount failed", "provider", p.Name(), "error", err)
				} else {
					ctx.Logger().Info("tool-subagent mounted", "provider", p.Name(), "toolName", toolName)
				}
			})
			disposeOff, _ = cordis.On(ctx, subagent.ProviderRemoved, func(name string) {
				if name == cfg.Provider {
					unmount()
				}
			})
			if present, ok := subs.GetProvider(cfg.Provider); ok {
				if err := mount(present); err != nil {
					disposeOn()
					disposeOff()
					return err
				}
			} else {
				ctx.Logger().Info(fmt.Sprintf("subagent provider %q not registered yet; the %q tool will register when it appears", cfg.Provider, toolName))
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					disposeOn()
					disposeOff()
					unmount()
					return nil
				}, nil
			})
		},
	}
}

// execute runs one delegation tool call (dsh tool execute).
func execute(
	ctx *cordis.Context,
	subs *subagent.Runtime,
	cfg *Config,
	backgroundEnabled, continuable bool,
	toolName string,
	args losslessjson.Value,
	rc tools.RunContext,
	signal context.Context,
) (losslessjson.Value, error) {
	rec, _ := args.(map[string]any)
	description := str(rec["description"])
	prompt := str(rec["prompt"])
	runInBackground := false
	hasBackground := false
	if v, ok := rec["run_in_background"].(bool); ok {
		runInBackground = v
		hasBackground = true
	}
	// dsh resolveDelegationRun：禁用时拒绝显式后台；continuable 默认
	// 后台（其后台结果无需 Task 收集），one-shot 默认前台。
	if !backgroundEnabled {
		if runInBackground {
			return nil, fmt.Errorf("run_in_background is disabled for this tool instance (enableRunInBackground: false)")
		}
	} else if !hasBackground {
		runInBackground = continuable
	}

	registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		return nil, fmt.Errorf("subagent tool requires a calling agent (agents service missing)")
	}
	parent, ok := registry.Get(rc.AgentID)
	if !ok {
		return nil, fmt.Errorf("subagent tool requires a calling agent (exec.agent was undefined)")
	}

	// Phase B model-selection seam: read the parent Session's captured
	// policy, fall back to the live settings namespace once for a
	// top-level Session, record it, and apply RequestedAgentOptions +
	// AssertAllowedModelSelection before the child is built. When the
	// tool is NOT opted in (modelSelectionSettings:false), reject any
	// model-facing route field at the JSON boundary (dsh
	// "hides and rejects route fields when selection is disabled").
	modelReq := subagentmodelselection.DelegationModelRequest{
		Provider:        str(rec["provider"]),
		Model:           str(rec["model"]),
		ReasoningEffort: str(rec["reasoning_effort"]),
	}
	if !cfg.ModelSelectionSettings {
		if subagentmodelselection.HasDelegationModelRequest(modelReq) {
			return nil, fmt.Errorf(
				"subagent tool %q does not accept `provider`, `model`, or `reasoning_effort` "+
					"(modelSelectionSettings is not enabled)",
				toolName,
			)
		}
	}

	maxDepth := subs.ResolveMaxDepth(cfg.MaxDepth)
	agentOptions := cfg.AgentOptions
	var selectionPolicy *subagentmodelselection.ModelSelectionPolicy
	if cfg.ModelSelectionSettings {
		selectionPolicy = resolveSessionSelectionPolicy(ctx, parent)
		merged, err := applyModelSelection(
			ctx, parent, cfg, modelReq, selectionPolicy,
		)
		if err != nil {
			return nil, err
		}
		agentOptions = merged
	}
	req := &subagent.StartRequest{
		Label:        description,
		Prompt:       []llm.ContentBlock{llm.NewTextBlock(prompt)},
		Parent:       parent,
		AgentOptions: agentOptions,
		Persona:      cfg.Persona,
		ToolFilter:   cfg.ToolFilter,
		MaxDepth:     maxDepth,
		Signal:       signal,
	}

	if runInBackground {
		if continuable {
			started, err := subs.StartContinuable(&subagent.ContinuableStartSpec{
				Provider: cfg.Provider,
				Label:    description,
				Request:  req,
				Signal:   signal,
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{"kind": "continuable", "subagentId": started.ChildID}, nil
		}
		// one-shot background path: hand the work to the jobs registry
		// (dsh tool-subagent JobStart.Run → hooks + done chan). Without a
		// jobs registry mounted the verbatim dsh error surfaces — same
		// graceful-degradation contract as before.
		jobsReg, ok := cordis.GetAs[jobs.JobRegistry](ctx, jobs.ServiceName)
		if !ok {
			return nil, fmt.Errorf("background jobs unavailable: load @deepseek-ai/dsh-jobs and @deepseek-ai/dsh-tool-jobs")
		}
		id, err := jobsReg.Start(jobs.JobStart{
			Kind:  jobs.JobKindSubagent,
			Label: description,
			Owner: parent,
			Run: func(jobs.JobHandle) jobs.JobHooks {
				return startBackgroundSubagent(subs, cfg.Provider, req)
			},
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"kind": "background", "jobId": id}, nil
	}

	run, err := subs.Start(cfg.Provider, req)
	if err != nil {
		return nil, err
	}
	return settleForegroundRun(run)
}

// resolveConfig parses the loader config map.
func resolveConfig(config any) (*Config, error) {
	cfg := &Config{
		ToolName:              "subagent",
		EnableRunInBackground: true,
		BackgroundMode:        "one-shot",
	}
	m, ok := config.(map[string]any)
	if !ok {
		return cfg, nil
	}
	if v, ok := m["provider"].(string); ok {
		cfg.Provider = v
	}
	if v, ok := m["toolName"].(string); ok {
		cfg.ToolName = v
	}
	if v, ok := m["enableRunInBackground"].(bool); ok {
		cfg.EnableRunInBackground = v
	}
	if v, ok := m["backgroundMode"].(string); ok {
		cfg.BackgroundMode = v
	}
	if v, ok := m["modelSelectionSettings"].(bool); ok {
		cfg.ModelSelectionSettings = v
	}
	if v, ok := m["maxDepth"].(int); ok {
		cfg.MaxDepth = v
	} else if v, ok := m["maxDepth"].(string); ok {
		cfg.MaxDepth = v
	} else if v, ok := m["maxDepth"].(float64); ok {
		cfg.MaxDepth = int(v)
	}
	if v, ok := m["persona"].(string); ok {
		cfg.Persona = v
	}
	if v, ok := m["agentOptions"].(map[string]any); ok {
		opts := &subagent.AgentOptionsOverrides{}
		if s, ok := v["provider"].(string); ok {
			opts.Provider = s
		}
		if s, ok := v["model"].(string); ok {
			opts.Model = s
		}
		if n, ok := v["maxTokens"].(int); ok {
			opts.MaxTokens = n
		}
		if s, ok := v["reasoningEffort"].(string); ok {
			opts.ReasoningEffort = s
		}
		cfg.AgentOptions = opts
	}
	if v, ok := m["toolFilter"].(map[string]any); ok {
		filter := &subagent.ToolFilter{}
		if arr, ok := v["allow"].([]any); ok {
			for _, e := range arr {
				if s, ok := e.(string); ok {
					filter.Allow = append(filter.Allow, s)
				}
			}
		}
		if arr, ok := v["deny"].([]any); ok {
			for _, e := range arr {
				if s, ok := e.(string); ok {
					filter.Deny = append(filter.Deny, s)
				}
			}
		}
		cfg.ToolFilter = filter
	}
	if cfg.Provider == "" {
		return nil, fmt.Errorf("tool-subagent: config `provider` is required")
	}
	return cfg, nil
}

func mustValue(v any) losslessjson.Value {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	out, err := losslessjson.Unmarshal(raw)
	if err != nil {
		panic(err)
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// startBackgroundSubagent is the producer Run() lambda for the
// one-shot background path (dsh tool-subagent runSpec.runInBackground).
// It owns the lifecycle of one subagent invocation: starts the in-process
// provider on a task-owned context (so the registry's Kill cancels
// the child), observes settlement, and translates the subagent
// StopReason into a jobs.JobOutcome.
//
// Returned JobHooks:
//   - Done: a buffered channel of size 1, closed exactly once when
//     settlement completes (success or failure). dsh equivalent:
//     hooks.done (Promise<JobOutcome>).
//   - Cancel: invokes task-owned context cancellation with the
//     supplied reason. dsh equivalent: hooks.cancel(reason).
//   - ReadOutput: nil. dsh omits ReadOutput for subagent jobs so
//     intermediate child state does not leak into the parent's
//     collected output.
func startBackgroundSubagent(subs *subagent.Runtime, provider string, req *subagent.StartRequest) jobs.JobHooks {
	taskCtx, cancelCause := context.WithCancelCause(context.Background())
	done := make(chan jobs.JobOutcome, 1)

	go func() {
		defer close(done)
		// Mirror req but replace Signal with the task-owned context so
		// the registry's Kill propagates into the provider.
		bReq := *req
		bReq.Signal = taskCtx

		run, err := subs.Start(provider, &bReq)
		if err != nil {
			detail := err.Error()
			done <- jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: detail}
			cancelCause(errors.New(detail))
			return
		}
		defer func() {
			if derr := run.Dispose(); derr != nil {
				// Disposal failure is reported via the next read,
				// not as the terminal outcome (the work already
				// settled and a second failure is downstream noise).
				_ = derr
			}
		}()
		<-run.Done
		result := run.Result()
		outcome := translateSubagentOutcome(result)
		done <- outcome
	}()

	return jobs.JobHooks{
		Cancel: func(reason string) {
			if reason == "" {
				reason = "killed by registry"
			}
			cancelCause(errors.New(reason))
		},
		Done: done,
		// ReadOutput intentionally nil: subagent intermediate state
		// stays in the child session log, not in the parent's
		// collected output. dsh parity.
	}
}

// translateSubagentOutcome maps a subagent Result.StopReason to the
// jobs.JobStatus vocabulary. The Detail carries the stop reason
// verbatim so callers can surface the reason text without
// re-decoding.
func translateSubagentOutcome(r subagent.Result) jobs.JobOutcome {
	// dsh run-settlement runOutcome: completed carries the child's final
	// text as the job result (handed to the model once by job_output);
	// a local abort is killed; every other reason fails with the stop
	// reason as detail and no partial output.
	switch r.StopReason {
	case subagent.StopReasonCompleted:
		var text strings.Builder
		for _, b := range r.Output {
			if b.Type == "text" {
				text.WriteString(b.Text)
			}
		}
		return jobs.JobOutcome{Status: jobs.JobStatusCompleted, Output: text.String()}
	case subagent.StopReasonAborted:
		return jobs.JobOutcome{Status: jobs.JobStatusKilled}
	}
	detail := r.StopReason
	if detail == "" {
		detail = "unknown"
	}
	return jobs.JobOutcome{Status: jobs.JobStatusFailed, Detail: detail}
}

func init() { loader.Register("tool-subagent", Plugin()) }

// resolveSessionSelectionPolicy returns the Session-authorized policy
// for the calling agent's Session, looking first at the agent's own
// captured projection cell and falling back to the agent's parent (for
// subagent-originated Sessions) before sampling the live settings
// namespace (dsh selectForAgent).
//
// When a non-empty policy is sampled from the live settings it is
// recorded onto the calling agent's Session via
// RecordSubagentModelSelection so subsequent reads observe the same
// cell — first-write-wins per projection unit.
func resolveSessionSelectionPolicy(
	ctx *cordis.Context,
	parent agent.Agent,
) *subagentmodelselection.ModelSelectionPolicy {
	projections, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		return nil
	}
	sess := parent.Session()
	if sess != nil {
		snap := projections.Snapshot(sess, []string{subagentmodelselection.ProjectionKey})
		if policy := subagentmodelselection.PolicyFromSnapshot(snap); policy != nil {
			return policy
		}
	}
	if parent.Session() != nil && parent.Session().Header().ParentSession != "" {
		if p, ok := registryGetAgent(ctx, parent.Session().Header().ParentSession); ok {
			if ps := p.Session(); ps != nil {
				snap := projections.Snapshot(ps, []string{subagentmodelselection.ProjectionKey})
				if policy := subagentmodelselection.PolicyFromSnapshot(snap); policy != nil {
					return policy
				}
			}
		}
	}
	svc, ok := cordis.GetAs[*subagentmodelselection.Service](ctx, subagentmodelselection.ServiceName)
	if !ok {
		return nil
	}
	current := svc.Current()
	if !current.Enabled || len(current.AllowedModels) == 0 {
		return nil
	}
	policy := &subagentmodelselection.ModelSelectionPolicy{
		Routes: append([]subagentmodelselection.AllowedModelRoute(nil), current.AllowedModels...),
	}
	if sess != nil {
		// Recording once before the first model request is a hard
		// invariant of the projection unit — duplicates are no-ops.
		_ = subagentmodelselection.RecordSubagentModelSelection(sess, policy.Routes)
	}
	return policy
}

// registryGetAgent is a small helper around cordis to look up an agent
// by id, returning nil when the agents service is absent.
func registryGetAgent(ctx *cordis.Context, id string) (agent.Agent, bool) {
	reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		return nil, false
	}
	return reg.Get(id)
}

// applyModelSelection merges a model-supplied route request over the
// tool's configured AgentOptions using subagentmodelselection helpers,
// validates the result against the Session's captured policy, and runs
// a preflight against the live LLM runtime when a route field was
// actually supplied (dsh requestedAgentOptions + assertAllowedModelSelection
// + preflightChildLlmRoute, adapted to the go-harness
// ResolveChildAgentOptions seam).
func applyModelSelection(
	ctx *cordis.Context,
	parent agent.Agent,
	cfg *Config,
	modelReq subagentmodelselection.DelegationModelRequest,
	policy *subagentmodelselection.ModelSelectionPolicy,
) (*subagent.AgentOptionsOverrides, error) {
	parentOpts := parent.Options()
	parentResolved := &subagentmodelselection.AgentOptionsResolved{
		Provider:        parentOpts.Provider,
		Model:           parentOpts.Model,
		ReasoningEffort: parentOpts.ReasoningEffort,
	}
	var configuredResolved *subagentmodelselection.AgentOptionsResolved
	if cfg.AgentOptions != nil {
		configuredResolved = &subagentmodelselection.AgentOptionsResolved{
			Provider:        cfg.AgentOptions.Provider,
			Model:           cfg.AgentOptions.Model,
			ReasoningEffort: cfg.AgentOptions.ReasoningEffort,
		}
	}
	resolved, err := subagentmodelselection.RequestedAgentOptions(
		parentResolved, configuredResolved, modelReq, policy != nil,
	)
	if err != nil {
		return nil, err
	}
	if err := subagentmodelselection.AssertAllowedModelSelection(
		policy, parentResolved, resolved, modelReq,
	); err != nil {
		return nil, err
	}
	requiresRoutePreflight := subagentmodelselection.HasDelegationModelRequest(modelReq) ||
		subagentmodelselection.HasConfiguredLlmSelection(configuredResolved)
	if !requiresRoutePreflight {
		return cfg.AgentOptions, nil
	}
	provider, model := "", ""
	if resolved != nil {
		provider, model = resolved.Provider, resolved.Model
	}
	if provider == "" && parentResolved != nil {
		provider, model = parentResolved.Provider, parentResolved.Model
	}
	if provider == "" || model == "" {
		return nil, fmt.Errorf("cannot select child LLM values without an effective provider and model")
	}
	llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if !ok {
		return nil, fmt.Errorf(
			"cannot resolve the selected child LLM route because the `llm` service is unavailable",
		)
	}
	if _, err := llmrt.ResolveModelInfo(ctx.Std(), provider, model); err != nil {
		return nil, fmt.Errorf("child LLM route %q failed preflight: %w", provider+"/"+model, err)
	}
	if resolved == nil || resolved.IsZero() {
		return cfg.AgentOptions, nil
	}
	return mergeIntoOptions(cfg.AgentOptions, resolved), nil
}

// mergeIntoOptions overlays a resolved (Provider, Model, ReasoningEffort)
// tuple over a configured AgentOptionsOverrides, leaving MaxTokens
// untouched. The caller must not retain either argument across mutations.
func mergeIntoOptions(
	base *subagent.AgentOptionsOverrides,
	resolved *subagentmodelselection.AgentOptionsResolved,
) *subagent.AgentOptionsOverrides {
	var out subagent.AgentOptionsOverrides
	if base != nil {
		out = *base
	}
	out.Provider = resolved.Provider
	out.Model = resolved.Model
	out.ReasoningEffort = resolved.ReasoningEffort
	return &out
}
