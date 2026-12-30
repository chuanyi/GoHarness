package workflowruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/subagent"
	wf "go-harness/core/workflow"
	wfworker "go-harness/core/workflow-worker"
	"go-harness/llm/llm"
)

// Plugin wiring: workflow-runtime hands its Executor to the
// "workflowEngine" service (core/workflow-worker); tool-workflow /
// tool-ralph drive runs through that service.
func init() { loader.Register("workflow-runtime", Plugin()) }

// ExecutorImpl implements workflowworker.Executor: one fresh goja realm
// per run (dsh: one confined process per run), children on the
// subagent runtime.
type ExecutorImpl struct {
	subs *subagent.Runtime
}

// Execute runs the script to its terminal result.
func (e *ExecutorImpl) Execute(ctx context.Context, script string, args any, _ wf.WorkflowRunInfo,
	sink wfworker.EventSink, parent any, limits wfworker.Limits) wf.WorkflowResult {
	port := &subagentPort{subs: e.subs, defaultProvider: limits.Provider}
	if ag, ok := parent.(agent.Agent); ok {
		port.parent = ag
	}
	out := NewExecution(ctx, Limits{
		MaxConcurrentAgents: limits.MaxConcurrentAgents,
		MaxTotalAgents:      limits.MaxTotalAgents,
		MaxItemsPerCall:     limits.MaxItemsPerCall,
		SyncTimeout:         time.Duration(limits.SyncTimeoutMs) * time.Millisecond,
	}, sink, port).Run(script, args)

	res := wf.WorkflowResult{StopReason: wf.StopReasonCompleted, Value: out.Value, AgentsStarted: out.AgentsStarted}
	if out.Err != nil {
		res.Value = nil
		res.StopReason = wf.StopReasonError
		res.Error = out.Err.Error()
		var we *wf.WorkflowError
		if errors.As(out.Err, &we) && we.Code == wf.ErrCodeCancelled {
			res.StopReason = wf.StopReasonCancelled
		}
	}
	return res
}

// subagentPort is the ChildPort over the subagent runtime (dsh host-side
// startAgent: provider resolution, capability gates, fresh context).
type subagentPort struct {
	subs            *subagent.Runtime
	parent          agent.Agent
	defaultProvider string
}

func (p *subagentPort) StartAgent(ctx context.Context, req AgentStartRequest) (ChildHandle, error) {
	provider := req.Provider
	if provider == "" {
		// Deployment-owned scripts (RALPH_SCRIPT) call agent() without
		// opts.provider and inherit the engine default.
		provider = p.defaultProvider
	}
	if provider == "" {
		return nil, fmt.Errorf("no subagent provider (pass opts.provider or configure the engine)")
	}
	if p.subs == nil {
		return nil, fmt.Errorf("no subagent provider registered for %q (subagent runtime missing)", provider)
	}
	sp, ok := p.subs.GetProvider(provider)
	if !ok {
		return nil, fmt.Errorf("no subagent provider registered for %q", provider)
	}
	if req.Schema != nil && !sp.Capabilities().OutputSchema {
		return nil, fmt.Errorf("workflow subagent provider %q does not support structured output", provider)
	}
	if sp.InheritsParentContext() {
		return nil, fmt.Errorf("workflow subagent provider %q inherits parent context; workflow children need a fresh-context provider", provider)
	}
	opts := &subagent.AgentOptionsOverrides{}
	if req.Model != "" {
		opts.Model = req.Model
	}
	startReq := &subagent.StartRequest{
		Label:        req.Label,
		Prompt:       []llm.ContentBlock{llm.NewTextBlock(req.Prompt)},
		Signal:       ctx,
		AgentOptions: opts,
		OutputSchema: req.Schema,
		Parent:       p.parent,
	}
	run, err := p.subs.Start(provider, startReq)
	if err != nil {
		return nil, err
	}
	return &subagentHandle{run: run}, nil
}

// subagentHandle adapts *subagent.Run to ChildHandle.
type subagentHandle struct {
	run     *subagent.Run
	dispose sync.Once
}

func (h *subagentHandle) ID() string { return h.run.ID }

func (h *subagentHandle) Await(ctx context.Context) (ChildResult, error) {
	select {
	case <-h.run.Done:
	case <-ctx.Done():
		// Both channels may be ready. Preserve an already settled child
		// without waiting for cancellation or disposal to finish.
		select {
		case <-h.run.Done:
		default:
			return ChildResult{}, ctx.Err()
		}
	}
	r := h.run.Result()
	return ChildResult{StopReason: r.StopReason, Text: outputText(r.Output), Structured: r.Structured}, nil
}

func (h *subagentHandle) Dispose() {
	h.dispose.Do(func() {
		if h.run.Dispose != nil {
			_ = h.run.Dispose()
		}
	})
}

// outputText flattens a child's final output to its text blocks (dsh
// outputText: text only, joined without a separator).
func outputText(blocks []llm.ContentBlock) string {
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type == llm.BlockText {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

// Plugin returns the cordis.Plugin descriptor for the workflow runtime.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "workflow-runtime",
		Inject: []string{"subagents", "workflowEngine"},
		Apply: func(ctx *cordis.Context, _ any) error {
			subs, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			if !ok {
				return fmt.Errorf("workflow-runtime: subagents service missing")
			}
			if !wfworker.SetExecutor(ctx, &ExecutorImpl{subs: subs}) {
				return fmt.Errorf("workflow-runtime: workflowEngine service not provided by workflow-worker (load order violation)")
			}
			return nil
		},
	}
}
