package workflow

import (
	"context"

	"gocordis/cordis"
)

// StartRequest is what a caller asks for when starting a workflow run
// (dsh WorkflowStartRequest). The engine validates script and meta
// synchronously; an invalid request throws before publication.
type StartRequest struct {
	// Script is the plain-JS script body (top-level await allowed;
	// ends with `return <json-value>`).
	Script string
	// Meta is the workflow's identity block, validated by the engine
	// before the body runs.
	Meta WorkflowMeta
	// Args is the optional input exposed verbatim to the script as the
	// `args` global.
	Args any
	// SubagentProvider is the optional engine-wide child-provider
	// override for this run. The script may NOT override this.
	SubagentProvider string
	// MaxTotalAgents is the optional per-run total-child ceiling.
	MaxTotalAgents int
	// Parent is the agent on whose behalf the run executes (parent of
	// every child). Required because every agent() spawned by the
	// script is attributed to that live agent.
	Parent any
	// Signal cancels the run when aborted.
	Signal context.Context
	// OnIssued runs synchronously once the run id is issued, before the
	// script is driven. Go-only: in dsh the worker publishes after
	// start() returns, so a caller can attach per-run listeners in time;
	// a Go engine drives the script on a goroutine and needs this hook
	// to give callers the same guarantee.
	OnIssued func(id WorkflowRunId)
}

// WorkflowRun is the holder-owned live workflow. Result never rejects;
// consumers may cancel and must call idempotent Dispose() to await
// script and child quiescence. dsh WorkflowRun interface.
type WorkflowRun interface {
	// ID returns the run's identity.
	ID() WorkflowRunId
	// Meta returns the validated meta block available before the
	// script body runs.
	Meta() WorkflowMeta
	// Result blocks until the run settles. Never rejects — failures
	// resolve into Result.StopReason != "completed".
	Result() WorkflowResult
	// Cancel cancels the run and its children.
	Cancel(reason string)
	// Dispose cancels if needed and awaits bounded settlement and
	// cleanup. Idempotent.
	Dispose() error
}

// WorkflowResult is the outcome resolved by a live workflow run
// (dsh WorkflowResult). Value is the script's materialized return
// value (nil when the script returned undefined) — meaningful only
// for StopReasonCompleted. A non-completed reason carries the failure
// in Error.
type WorkflowResult struct {
	// Value is the script's return value. nil for no return.
	Value any
	// StopReason is why the run settled.
	StopReason WorkflowStopReason
	// Error is the failure message (present iff StopReason is not
	// StopReasonCompleted).
	Error string
	// AgentsStarted is how many agent() calls the run accepted over
	// its whole lifetime. On graceful settlement this is the
	// script-side count (calls still queued for a concurrency slot
	// included); on a termination path it degrades to the
	// host-observed count.
	AgentsStarted int
}

// EngineConfig is the deployment-time configuration for a workflow
// engine implementation. Defaults mirror dsh
// packages/workflow/workflow-worker-thread/src/index.ts:32-49.
type EngineConfig struct {
	// SubagentProvider is the ctx.subagents provider children run on.
	// dsh default: "spawn".
	SubagentProvider string
	// MaxConcurrentAgents caps concurrent agent() calls (FIFO slot
	// manager). 0 means auto: min(16, max(1, cores-2)).
	MaxConcurrentAgents int
	// MaxTotalAgents is the runaway-loop backstop — total agent()
	// calls one run may start. dsh default: 1000.
	MaxTotalAgents int
	// MaxItemsPerCall is the items accepted by a single
	// parallel()/pipeline() call. dsh default: 4096.
	MaxItemsPerCall int
	// SyncTimeoutMs is the vm timeout for the script's initial
	// synchronous slice (dsh's vm.Script timeout). dsh default: 5000.
	SyncTimeoutMs int
	// DisposeGraceMs is how long after cancellation an unsettled
	// script may keep running before the run force-settles "canceled"
	// and the worker is terminated. dsh default: 5000.
	DisposeGraceMs int
}

// WorkflowEngine is the service contract (dsh WorkflowEngine).
// Concrete implementations live in core/workflow-worker/.
//
// All errors thrown by Start resolve synchronously (meta/body/script
// parse failures surface before publication); a live run's Result
// never rejects.
//
// Lifecycle listener failures are contained and logged — a misbehaving
// listener cannot break the workflow/* emit pipeline.
type WorkflowEngine interface {
	// Start parses and executes a workflow script.
	Start(req StartRequest) (WorkflowRun, error)
}

// emitWorkflowEvent is the canonical emit-with-containment helper.
// Mirrors dsh WorkflowEngine.emitWorkflowEvent
// (packages/workflow/workflow/src/index.ts:175-186) — a listener
// panic or async rejection is caught and logged, so the workflow/*
// stream never breaks the run's settlement race.
//
// Callers SHOULD use this helper instead of calling cordis.Emit
// directly, because it preserves the dsh containment invariant.
func emitWorkflowEvent(ctx *cordis.Context, name string, payload any) {
	defer func() {
		// swallow listener panics — the run's settlement must not
		// depend on consumer health.
		_ = recover()
	}()
	switch name {
	case "workflow/start":
		if p, ok := payload.(StartPayload); ok {
			cordis.Emit(ctx, Start, p)
		}
	case "workflow/phase":
		if p, ok := payload.(PhasePayload); ok {
			cordis.Emit(ctx, Phase, p)
		}
	case "workflow/log":
		if p, ok := payload.(LogPayload); ok {
			cordis.Emit(ctx, Log, p)
		}
	case "workflow/agent-start":
		if p, ok := payload.(AgentStartPayload); ok {
			cordis.Emit(ctx, AgentStart, p)
		}
	case "workflow/agent-end":
		if p, ok := payload.(AgentEndPayload); ok {
			cordis.Emit(ctx, AgentEnd, p)
		}
	case "workflow/end":
		if p, ok := payload.(EndPayload); ok {
			cordis.Emit(ctx, End, p)
		}
	}
}

// EmitWorkflowEvent is the public emit helper exposed to engine
// implementations in core/workflow-worker/.
func EmitWorkflowEvent(ctx *cordis.Context, name string, payload any) {
	emitWorkflowEvent(ctx, name, payload)
}
