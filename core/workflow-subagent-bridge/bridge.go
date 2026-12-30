// Package workflow-subagent-bridge is the adapter between the
// script-side workflow runtime (core/workflow-runtime) and the
// host-side subagent seam (core/subagent).
//
// The runtime speaks workflowruntime.ChildPort (an interface that
// only knows about prompts, options, and materialized values).
// This package translates those into subagent.Runtime.Start calls
// and harvests the resulting subagent.Run handles back to the
// runtime.
//
// This is the NEW package in the Go port — dsh had this same
// responsibility split between workflow-worker-thread/src/host.ts
// (the message protocol) and the parent's subagent seam. We
// collapse it into one adapter because Go's goroutine + ctx
// eliminates the worker_threads boundary.
package workflowsubagentbridge

import (
	"context"
	"fmt"

	"go-harness/core/agent"
	"go-harness/core/subagent"
	"go-harness/llm/llm"

	"go-harness/util/losslessjson"
)

// AgentStartRequest is the request shape passed from the runtime's
// agent() hook. Re-declared here (rather than imported from
// core/workflow-runtime) to avoid the runtime ↔ bridge cycle.
// The runtime's AgentStartRequest has identical fields; the runtime
// plugin builds a thin conversion to/from this struct at call time.
type AgentStartRequest struct {
	Prompt   string
	Label    string
	Phase    string
	Schema   any
	Provider string
	Model    string
}

// ChildHandle is the host-side handle a script's agent() call awaits.
// Same fields as runtime.ChildHandle — the runtime plugin adapts via
// thin wrappers at the call boundary.
type ChildHandle interface {
	ID() string
	// Materialize returns the child's terminal value as an any.
	Materialize() (any, error)
}

// Bridge implements the host-side seam the workflow runtime calls
// when the script invokes agent(prompt, opts).
type Bridge struct {
	subs   *subagent.Runtime
	parent agent.Agent
	// providerOverride, when non-empty, takes precedence over the
	// request's provider.
	providerOverride string
	// agentCount accumulates the lifetime number of started children
	// — used by the engine to populate WorkflowResult.AgentsStarted.
	agentCount int
}

// NewBridge allocates a Bridge for a given subagent runtime. parent
// is the agent on whose behalf every child runs.
func NewBridge(subs *subagent.Runtime, parent agent.Agent) *Bridge {
	return &Bridge{subs: subs, parent: parent}
}

// StartAgent dispatches a child subagent via the configured provider.
// The req.Label and req.Schema fields are honored when supplied;
// an empty Schema means the child returns plain text.
func (b *Bridge) StartAgent(ctx context.Context, req AgentStartRequest) (ChildHandle, error) {
	provider := b.providerOverride
	if provider == "" {
		provider = req.Provider
	}
	if provider == "" {
		return nil, fmt.Errorf("workflow-subagent-bridge: no subagent provider configured (set engine Config.Provider or pass opts.provider)")
	}
	p, ok := b.subs.GetProvider(provider)
	if !ok {
		return nil, fmt.Errorf("no subagent provider registered for %q", provider)
	}
	// Capability gate (parity with dsh runtime.ts:218-230).
	if req.Schema != nil {
		if !p.Capabilities().OutputSchema {
			return nil, fmt.Errorf("workflow subagent provider %q does not support structured output", provider)
		}
	}
	if p.InheritsParentContext() {
		return nil, fmt.Errorf("workflow subagent provider %q inherits parent context; the workflow runtime requires a fresh-context provider", provider)
	}

	prompt := []llm.ContentBlock{llm.NewTextBlock(req.Prompt)}
	var schema losslessjson.Value
	if s, ok := req.Schema.(string); ok && s != "" {
		schema = losslessjson.MustUnmarshal([]byte(s))
	}
	opts := &subagent.AgentOptionsOverrides{}
	if req.Model != "" {
		opts.Model = req.Model
	}

	startReq := &subagent.StartRequest{
		Label:        req.Label,
		Prompt:       prompt,
		Signal:       ctx,
		AgentOptions: opts,
		OutputSchema: schema,
	}
	if b.parent != nil {
		startReq.Parent = b.parent
	}
	run, err := b.subs.Start(provider, startReq)
	if err != nil {
		return nil, err
	}
	b.agentCount++
	return &subagentHandle{run: run, structured: req.Schema != nil}, nil
}

// AwaitResult blocks until the child settles and returns either the
// captured structured value (when a schema was supplied) or the
// joined text output.
func (b *Bridge) AwaitResult(ctx context.Context, handle ChildHandle) (any, error) {
	h, ok := handle.(*subagentHandle)
	if !ok {
		return nil, fmt.Errorf("workflow-subagent-bridge: unexpected handle type %T", handle)
	}
	result := h.run.Result()
	if result.StopReason == "error" || result.StopReason == "cancelled" { //nolint:misspell
		return nil, fmt.Errorf("subagent run ended: stopReason=%s", result.StopReason)
	}
	if h.structured {
		if result.Structured == nil {
			return nil, nil
		}
		return result.Structured, nil
	}
	if len(result.Output) == 0 {
		return "", nil
	}
	out := ""
	for _, blk := range result.Output {
		if blk.Type == "text" || blk.Type == "reasoning" {
			out += blk.Text
		}
	}
	return out, nil
}

// subagentHandle is the ChildHandle implementation backed by
// *subagent.Run.
type subagentHandle struct {
	run        *subagent.Run
	structured bool
}

// ID exposes the subagent session id (used by the engine for the
// workflow/agent-* ChildID field).
func (h *subagentHandle) ID() string {
	if h.run == nil {
		return ""
	}
	return h.run.ID
}

// Materialize implements ChildHandle — used by the runtime when the
// script awaits the agent() call.
func (h *subagentHandle) Materialize() (any, error) {
	if h.run == nil {
		return nil, fmt.Errorf("workflow-subagent-bridge: nil handle")
	}
	result := h.run.Result()
	if result.StopReason == "error" || result.StopReason == "cancelled" { //nolint:misspell
		return nil, fmt.Errorf("subagent run ended: stopReason=%s", result.StopReason)
	}
	if h.structured {
		if result.Structured == nil {
			return nil, nil
		}
		return result.Structured, nil
	}
	if len(result.Output) == 0 {
		return "", nil
	}
	out := ""
	for _, blk := range result.Output {
		if blk.Type == "text" || blk.Type == "reasoning" {
			out += blk.Text
		}
	}
	return out, nil
}

// AgentCount returns the lifetime number of children started by this
// Bridge. The executor uses this to populate WorkflowResult.AgentsStarted.
func (b *Bridge) AgentCount() int { return b.agentCount }

// BridgeChildPortAdapter adapts the Bridge to the
// workflowruntime.ChildPort interface (declared in the runtime
// package — the bridge itself cannot import the runtime due to a
// cycle, so the adapter lives in the runtime plugin instead).
//
// To use, the runtime's plugin.go constructs a ChildPort by
// wrapping the Bridge methods directly; this type is reserved for
// future use where the runtime needs an explicit ChildPort value.
type BridgeChildPortAdapter struct{ B *Bridge }

// Make sure the adapter compiles even if unused — its presence keeps
// the bridge API discoverable from outside without triggering the
// runtime import.
var _ BridgeChildPortAdapter
