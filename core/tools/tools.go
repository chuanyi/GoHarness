// Package tools is the Go port of @deepseek-ai/dsh-tools: the tool registry
// (ctx service "tools") and the execution pipeline
// tools/pre-execute → tools/execute → tools/post-execute → tools/result.
//
// Go adaptation (§3.1 of docs/migration.md): the three waterfalls run
// synchronous fast middleware under the scheduler lock; the tool body itself
// executes outside the lock, between the execute waterfall and the
// post-execute waterfall.
package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// PreExecuteEvent is the tools/pre-execute waterfall (dsh): decide allow or
// deny before the body runs.
var PreExecuteEvent = cordis.NewWaterfallEvent[*PreExecuteRequest, any]("tools/pre-execute")

// ExecuteEvent is the tools/execute waterfall (dsh): around-dispatch
// middleware. The fallback marks RunBody; the body runs after the waterfall.
var ExecuteEvent = cordis.NewWaterfallEvent[*ExecuteRequest, any]("tools/execute")

// PostExecuteEvent is the tools/post-execute waterfall (dsh): accept,
// replace, or block a normalized result.
var PostExecuteEvent = cordis.NewWaterfallEvent[*PostExecuteRequest, any]("tools/post-execute")

// ResultEvent is the tools/result emit (dsh): one firing per completed call.
var ResultEvent = cordis.NewEmitEvent[ResultPayload]("tools/result")

// ChangeEvent fires when the registered tool set changed (dsh tools/change,
// deliberately unfiltered).
var ChangeEvent = cordis.NewEmitEvent[struct{}]("tools/change")

// Decisions of the pipeline waterfalls.
const (
	DecisionAllow   = "allow"
	DecisionDeny    = "deny"
	DecisionAccept  = "accept"
	DecisionReplace = "replace"
	DecisionBlock   = "block"
)

// RunContext is the execution identity a tool body sees (dsh ToolRunContext
// subset). Session is the owning agent session; it is nil for non-agent
// callers (dsh: exec.agent is undefined for them).
type RunContext struct {
	CallID  string
	AgentID string
	Session *session.Session
	Signal  context.Context
}

// ToolDefinition is one registered tool (dsh ToolDefinition): a JSON-schema
// description plus the canonical lossless-JSON executor.
type ToolDefinition struct {
	Name            string
	Description     string
	Parameters      losslessjson.Value
	ConcurrencySafe bool
	// DisplayTitle is the human-readable title the front-end uses for
	// the tool-call card (dsh ToolDefinition.presentCall.title). When
	// empty, the FE falls back to the tool's Name (or a kebab-cased
	// label thereof). Optional; tools that need a context-dependent
	// title (e.g. exit_plan_mode reads firstHeading(args.plan) at
	// runtime) cannot express that here today — full dsh parity
	// requires the presentCall runtime hook (see migration §9b).
	DisplayTitle string
	// RequiresApproval marks a tool that must pass the approval gate before
	// its body runs (dsh: plugins request approval via tools/pre-execute;
	// the Go adaptation is a dedicated hook called outside the scheduler
	// lock, see docs/migration.md §3.1).
	RequiresApproval bool
	// TimeoutMs is the cooperative deadline enforced by the
	// timeout-policy plugin (dsh ToolDefinition.timeoutMs). Zero means no
	// deadline — the tool is delegated untouched.
	TimeoutMs int
	// Execute runs one accepted call and returns only its canonical
	// lossless-JSON value (dsh ToolDefinition.execute).
	Execute func(ctx context.Context, args losslessjson.Value, rc RunContext) (losslessjson.Value, error)
	// Render turns the canonical value into model-facing content (dsh
	// render(args, value)); the default marshals the value as JSON text.
	Render func(args, value losslessjson.Value) ([]llm.ContentBlock, error)
	// PresentationMeta derives the opaque, JSON-safe tool/result `meta` a
	// client card renders from (dsh output.presentationMeta), e.g. a read
	// window or an edit diff. Optional; runs only for successful calls.
	PresentationMeta func(args, value losslessjson.Value) losslessjson.Value
	// VisibleTo narrows a globally registered tool to some agents (the Go
	// stand-in for dsh registering a tool in one Session's scope). A tool
	// it hides vanishes from that agent's prompt AND refuses execution.
	// Optional; nil means visible to every agent.
	VisibleTo func(agentID string) bool
	// SchemaFor is the per-agent model-facing schema when description or
	// parameters differ by Session (dsh scoped tool definitions, e.g. the
	// subagent tool's route fields only where model selection is on).
	// Optional; nil or a nil result means Description + Parameters. The
	// returned name is ignored.
	SchemaFor func(agentID string) *llm.ToolSchema
}

// ApprovalFunc decides whether one call may run. It runs OUTSIDE the
// scheduler lock (it may block on user input); (allowed, reason, err).
type ApprovalFunc func(input ExecutionInput, def *ToolDefinition) (bool, string, error)

// ExecutionInput is one model-requested call (dsh ToolExecutionInput
// subset).
type ExecutionInput struct {
	CallID    string
	Name      string
	Arguments losslessjson.Value
	AgentID   string
	Session   *session.Session
	Signal    context.Context
}

// ExecutionResult is the normalized outcome (dsh ToolExecutionResult).
type ExecutionResult struct {
	CallID  string
	Name    string
	Value   losslessjson.Value
	Content []llm.ContentBlock
	IsError bool
	Error   string
	// Meta is the definition's PresentationMeta for a successful call
	// (persisted as tool/result data.meta); nil when absent.
	Meta losslessjson.Value
	// AdditionalContexts are user-role messages a post-execute listener
	// attached (dsh ToolResult.additionalContexts). The agent loop queues
	// them for the next step boundary; they must never be logged between
	// a tool call and its result (providers reject an assistant
	// tool_calls message not immediately followed by its tool messages).
	AdditionalContexts []llm.Message
}

// PreExecuteRequest is the tools/pre-execute payload.
type PreExecuteRequest struct {
	Input    ExecutionInput
	Decision string // allow | deny
	Reason   string
}

// ExecuteRequest is the tools/execute payload. The fallback sets RunBody;
// a listener may instead short-circuit with a prepared Result.
type ExecuteRequest struct {
	Input   ExecutionInput
	RunBody bool
	Result  *ExecutionResult
}

// PostExecuteRequest is the tools/post-execute payload: a listener may
// replace Result or block it (Decision).
type PostExecuteRequest struct {
	Input    ExecutionInput
	Result   ExecutionResult
	Decision string // accept | replace | block
	Reason   string
	// AdditionalContexts rides both decisions (dsh PostToolDecision
	// additionalContexts): listeners append, never veto by it.
	AdditionalContexts []llm.Message
}

// ResultPayload is the tools/result payload.
type ResultPayload struct {
	Input  ExecutionInput
	Result ExecutionResult
}

// PostHook runs after the post-execute waterfall decision and before
// tools/result fires, OUTSIDE the scheduler lock — it may block on storage
// (dsh spill-policy async post-execute listener; the §3.1 adaptation, same
// shape as the approval gate). The hook is best-effort: it shapes the
// accepted result but must never fail the call itself.
type PostHook func(input ExecutionInput, post *PostExecuteRequest)

// PreRunHook runs right before an accepted call's body, OUTSIDE the
// scheduler lock, so it may block on IO (dsh async tools/pre-execute
// listener adaptation, e.g. workspace-changes copying a file before a file
// tool mutates it and waiting for its pending snapshot). It observes the
// call and cannot change or deny it.
type PreRunHook func(input ExecutionInput)

type preRunEntry struct {
	id uint64
	fn PreRunHook
}

// ToolRuntime is the ctx service "tools" (dsh ToolRuntime).
type ToolRuntime struct {
	ctx *cordis.Context

	mu      sync.RWMutex
	defs    map[string]*ToolDefinition
	seq     map[string]int // registration order per name
	approve ApprovalFunc   // optional approval gate (installed by user-approval)
	post    PostHook       // optional post-execute result shaper (spill-policy)
	preRun  []preRunEntry  // pre-body observers, in registration order
	preSeq  uint64
}

// NewRuntime creates the service bound to ctx.
func NewRuntime(ctx *cordis.Context) *ToolRuntime {
	return &ToolRuntime{ctx: ctx, defs: map[string]*ToolDefinition{}, seq: map[string]int{}}
}

// Ctx returns the context the pipeline waterfalls dispatch on (the runtime
// owner context). The subagent structured-output runtime registers its
// guard and capture listeners there, because tool bodies run through this
// exact context's waterfalls.
func (rt *ToolRuntime) Ctx() *cordis.Context { return rt.ctx }

// Register records a tool definition; the returned disposer removes it
// (dsh ToolRuntime.register).
func (rt *ToolRuntime) Register(def *ToolDefinition) (func(), error) {
	if def == nil || def.Name == "" {
		return nil, fmt.Errorf("tools: tool definition needs a name")
	}
	rt.mu.Lock()
	if _, dup := rt.defs[def.Name]; dup {
		rt.mu.Unlock()
		return nil, fmt.Errorf("tools: tool %q already registered", def.Name)
	}
	rt.defs[def.Name] = def
	rt.seq[def.Name] = len(rt.seq)
	rt.mu.Unlock()
	cordis.Emit(rt.ctx, ChangeEvent, struct{}{})
	return func() {
		rt.mu.Lock()
		delete(rt.defs, def.Name)
		delete(rt.seq, def.Name)
		rt.mu.Unlock()
		cordis.Emit(rt.ctx, ChangeEvent, struct{}{})
	}, nil
}

// SetApprovalHook installs the approval gate consulted for tools with
// RequiresApproval (called outside the scheduler lock, so it may block).
func (rt *ToolRuntime) SetApprovalHook(fn ApprovalFunc) {
	rt.mu.Lock()
	rt.approve = fn
	rt.mu.Unlock()
}

// SetPostHook installs the post-execute result shaper (dsh tools/post-
// execute async listener adaptation; called outside the scheduler lock —
// it may block on storage). One hook per runtime; last install wins.
func (rt *ToolRuntime) SetPostHook(fn PostHook) {
	rt.mu.Lock()
	rt.post = fn
	rt.mu.Unlock()
}

// AddPreRunHook installs a pre-body observer; the returned disposer
// removes it. Hooks run in registration order.
func (rt *ToolRuntime) AddPreRunHook(fn PreRunHook) func() {
	rt.mu.Lock()
	rt.preSeq++
	id := rt.preSeq
	rt.preRun = append(rt.preRun, preRunEntry{id: id, fn: fn})
	rt.mu.Unlock()
	return func() {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for i, e := range rt.preRun {
			if e.id == id {
				rt.preRun = append(rt.preRun[:i:i], rt.preRun[i+1:]...)
				return
			}
		}
	}
}

// Get resolves a tool by name.
func (rt *ToolRuntime) Get(name string) (*ToolDefinition, bool) {
	rt.mu.RLock()
	d, ok := rt.defs[name]
	rt.mu.RUnlock()
	return d, ok
}

// List returns the tool schemas in registration order (dsh schemas()).
func (rt *ToolRuntime) List() []llm.ToolSchema {
	rt.mu.RLock()
	type named struct {
		name string
		seq  int
	}
	order := make([]named, 0, len(rt.defs))
	for name := range rt.defs {
		order = append(order, named{name, rt.seq[name]})
	}
	rt.mu.RUnlock()
	slices.SortFunc(order, func(a, b named) int { return cmp.Compare(a.seq, b.seq) })
	out := make([]llm.ToolSchema, 0, len(order))
	rt.mu.RLock()
	for _, n := range order {
		d := rt.defs[n.name]
		out = append(out, llm.ToolSchema{Name: d.Name, Description: d.Description, Parameters: d.Parameters})
	}
	rt.mu.RUnlock()
	return out
}

// Execute runs one call through the pipeline (dsh ToolRuntime.execute).
func (rt *ToolRuntime) Execute(input ExecutionInput) (ExecutionResult, error) {
	rt.mu.RLock()
	def, known := rt.defs[input.Name]
	rt.mu.RUnlock()
	if !known {
		return rt.RejectUnknown(input), nil
	}
	return rt.executeKnown(def, input)
}

// RejectUnknown emits the UNKNOWN_TOOL result for a name this runtime does
// not serve (dsh registry miss, including a tool the per-agent filter
// removed — one visibility: it neither appears in the prompt nor executes).
func (rt *ToolRuntime) RejectUnknown(input ExecutionInput) ExecutionResult {
	res := ExecutionResult{
		CallID:  input.CallID,
		Name:    input.Name,
		IsError: true,
		Error:   "UNKNOWN_TOOL",
		Content: []llm.ContentBlock{llm.NewTextBlock("unknown tool: " + input.Name)},
	}
	cordis.Emit(rt.ctx, ResultEvent, ResultPayload{Input: input, Result: res})
	return res
}

// ExecuteDef runs one already-resolved definition through the pipeline
// (dsh ToolRuntime.execute on a scoped registry view). The subagent seam's
// per-agent overlays resolve scoped/filtered definitions outside this
// registry, so the executor needs a known-def entry point; the pipeline
// itself is identical.
func (rt *ToolRuntime) ExecuteDef(def *ToolDefinition, input ExecutionInput) (ExecutionResult, error) {
	return rt.executeKnown(def, input)
}

// executeKnown runs the pipeline for a known tool.
func (rt *ToolRuntime) executeKnown(def *ToolDefinition, input ExecutionInput) (ExecutionResult, error) {
	// 1. tools/pre-execute (dsh: allow/deny decision).
	pre := &PreExecuteRequest{Input: input}
	if _, err := cordis.Waterfall(rt.ctx, PreExecuteEvent, pre, func() (any, error) {
		pre.Decision = DecisionAllow
		return nil, nil
	}); err != nil {
		return ExecutionResult{}, err
	}
	if pre.Decision == DecisionDeny {
		res := ExecutionResult{
			CallID:  input.CallID,
			Name:    input.Name,
			IsError: true,
			Error:   pre.Reason,
			Content: []llm.ContentBlock{llm.NewTextBlock("tool denied: " + pre.Reason)},
		}
		return rt.postExecute(input, res, true)
	}

	// 2. tools/execute (dsh: around-dispatch; the body runs after the
	// waterfall, outside the scheduler lock).
	exec := &ExecuteRequest{Input: input}
	if _, err := cordis.Waterfall(rt.ctx, ExecuteEvent, exec, func() (any, error) {
		exec.RunBody = true
		return nil, nil
	}); err != nil {
		return ExecutionResult{}, err
	}

	// 2.5 Approval gate (dsh approval via tools/pre-execute; the Go
	// adaptation runs it here, outside every waterfall — it may block on
	// the user).
	if def.RequiresApproval {
		rt.mu.RLock()
		approve := rt.approve
		rt.mu.RUnlock()
		if approve != nil {
			allowed, reason, aerr := approve(input, def)
			if aerr != nil {
				res := ExecutionResult{
					CallID:  input.CallID,
					Name:    input.Name,
					IsError: true,
					Error:   aerr.Error(),
					Content: []llm.ContentBlock{llm.NewTextBlock("approval error: " + aerr.Error())},
				}
				return rt.postExecute(input, res, true)
			}
			if !allowed {
				res := ExecutionResult{
					CallID:  input.CallID,
					Name:    input.Name,
					IsError: true,
					Error:   reason,
					Content: []llm.ContentBlock{llm.NewTextBlock("tool not approved: " + reason)},
				}
				return rt.postExecute(input, res, true)
			}
		}
	}

	var res ExecutionResult
	if !exec.RunBody && exec.Result != nil {
		res = *exec.Result
	} else {
		signal := input.Signal
		if signal == nil {
			signal = rt.ctx.Std()
		}
		rt.mu.RLock()
		hooks := append([]preRunEntry(nil), rt.preRun...)
		rt.mu.RUnlock()
		for _, h := range hooks {
			h.fn(input)
		}
		value, err := def.Execute(signal, input.Arguments, RunContext{CallID: input.CallID, AgentID: input.AgentID, Session: input.Session, Signal: signal})
		if err != nil {
			res = ExecutionResult{
				CallID:  input.CallID,
				Name:    input.Name,
				IsError: true,
				Error:   err.Error(),
				Content: []llm.ContentBlock{llm.NewTextBlock("tool error: " + err.Error())},
			}
			return rt.postExecute(input, res, true)
		}
		content, cerr := renderContent(def, input.Arguments, value)
		if cerr != nil {
			value = map[string]any{"error": cerr.Error()}
			content = []llm.ContentBlock{llm.NewTextBlock("tool render error: " + cerr.Error())}
		}
		res = ExecutionResult{CallID: input.CallID, Name: input.Name, Value: value, Content: content}
		if cerr == nil && def.PresentationMeta != nil {
			res.Meta = def.PresentationMeta(input.Arguments, value)
		}
	}

	// 3. tools/post-execute (dsh: accept/replace/block) + 4. tools/result.
	return rt.postExecute(input, res, false)
}

// postExecute runs the post-execute waterfall then fires tools/result.
// Post-execute still runs for errors (dsh post-result path); only the
// final-result decision bypasses it — the slice keeps one path for both.
func (rt *ToolRuntime) postExecute(input ExecutionInput, res ExecutionResult, skipPost bool) (ExecutionResult, error) {
	if !skipPost {
		post := &PostExecuteRequest{Input: input, Result: res}
		if _, err := cordis.Waterfall(rt.ctx, PostExecuteEvent, post, func() (any, error) {
			post.Decision = DecisionAccept
			return nil, nil
		}); err != nil {
			return ExecutionResult{}, err
		}
		if post.Decision == DecisionBlock {
			res.IsError = true
			res.Error = post.Reason
			res.Content = []llm.ContentBlock{llm.NewTextBlock("tool result blocked: " + post.Reason)}
		}
		res = post.Result
		// 锁外结果整形（dsh 异步 post-execute 监听器的 Go 适配）：spill-
		// policy 等在此裁剪已接受的超长文本结果。决策为 block 时跳过
		// （纠正性反馈不整形）。
		if post.Decision != DecisionBlock {
			rt.mu.RLock()
			hook := rt.post
			rt.mu.RUnlock()
			if hook != nil {
				hook(input, post)
				res = post.Result
			}
		}
		if len(post.AdditionalContexts) > 0 {
			res.AdditionalContexts = append(append([]llm.Message(nil), res.AdditionalContexts...), post.AdditionalContexts...)
		}
	}
	cordis.Emit(rt.ctx, ResultEvent, ResultPayload{Input: input, Result: res})
	return res, nil
}

func renderContent(def *ToolDefinition, args, value losslessjson.Value) ([]llm.ContentBlock, error) {
	if def.Render != nil {
		return def.Render(args, value)
	}
	raw, err := losslessjson.Marshal(value)
	if err != nil {
		return nil, err
	}
	return []llm.ContentBlock{llm.NewTextBlock(string(raw))}, nil
}

func init() { loader.Register("tools", Plugin()) }

// Plugin provides the tools service (dsh: ToolRuntime extends Service,
// static inject = ['systemPrompt']).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tools",
		Inject: []string{"systemPrompt"},
		Apply: func(ctx *cordis.Context, config any) error {
			// The systemPrompt dependency gates this plugin (dsh static
			// inject); tool schemas reach prompts via the agent loop.
			if _, ok := ctx.Get("systemPrompt"); !ok {
				return fmt.Errorf("tools: systemPrompt service missing")
			}
			rt := NewRuntime(ctx)
			_, err := ctx.Provide("tools", rt, nil)
			if err != nil {
				return err
			}
			// Built-in tools moved out: todo is its own cordis plugin
			// (core/todo, mirroring dsh packages/todo/tool-todo). See
			// cordis.yml's `tool-todo` entry.
			return nil
		},
	}
}
