package workflowworker

import (
	"context"
	"fmt"
	"sync"
	"time"

	"gocordis/cordis"

	"go-harness/core/subagent"
	"go-harness/core/workflow"
)

// Executor is the seam between the engine and the script runtime.
// The engine calls Executor.Execute when Start fires; the runtime
// runs the script, emits workflow/* events on the provided sink,
// and returns the terminal WorkflowResult.
//
// We keep this as an interface so the engine package never imports
// goja — the runtime package supplies the implementation.
type Executor interface {
	// Execute runs the script, returning the terminal result.
	//
	// limits are the run's resolved caps (dsh WorkerLimits). Provider is
	// the engine-level child provider used when the script's agent()
	// call omits opts.provider (dsh host-side ctor `provider`, applied
	// unless the call overrides it): req.SubagentProvider if non-empty,
	// else e.cfg.Provider (ResolveConfig default "spawn").
	Execute(ctx context.Context, script string, args any, info workflow.WorkflowRunInfo,
		sink EventSink, parent any, limits Limits) workflow.WorkflowResult
}

// Limits are one run's resolved resource caps (dsh WorkerLimits) plus
// the default child provider.
type Limits struct {
	MaxConcurrentAgents int
	MaxTotalAgents      int
	MaxItemsPerCall     int
	SyncTimeoutMs       int
	Provider            string
}

// EventSink receives the lifecycle events the script runtime emits.
// The engine translates each into a workflow.EmitEvent.
type EventSink interface {
	OnPhase(title string)
	OnLog(message string)
	OnAgentStart(seq int, label, phase, childID string)
	OnAgentEnd(seq int, label, phase, childID string, outcome workflow.WorkflowAgentOutcome)
}

// Engine is the cordis service that publishes "workflowEngine" —
// model-facing tools (tool-workflow, tool-ralph) consume it via
// Inject: ["workflowEngine"]. Implements workflow.WorkflowEngine.
type Engine struct {
	mu        sync.Mutex
	cfg       Config
	executor  Executor
	subagents *subagent.Runtime
	// emits is the cordis context — captured during Apply; used to
	// emit workflow/* events. nil until Apply runs.
	emits *cordis.Context
}

// NewEngine constructs an Engine. Apply must be called before Start.
func NewEngine(cfg Config, subs *subagent.Runtime, exec Executor) *Engine {
	return &Engine{cfg: ResolveConfig(cfg), subagents: subs, executor: exec}
}

// Start implements workflow.WorkflowEngine. Synchronously validates
// meta + body; returns a WorkflowRun whose Result() resolves when
// the script settles.
func (e *Engine) Start(req workflow.StartRequest) (workflow.WorkflowRun, error) {
	if err := validateMetaForEngine(req.Meta); err != nil {
		return nil, err
	}
	if req.Script == "" {
		return nil, workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument,
			"workflow script body is empty")
	}
	if e.executor == nil {
		return nil, workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument,
			"workflow engine has no executor configured")
	}
	if e.subagents == nil && req.SubagentProvider == "" && e.cfg.Provider == "" {
		return nil, workflow.NewWorkflowError(workflow.ErrCodeInvalidArgument,
			"workflow engine has no subagent provider configured")
	}

	info := workflow.WorkflowRunInfo{
		ID:   newRunID(),
		Meta: req.Meta,
	}
	wr := newWorkerRun(info, req, e)
	if req.OnIssued != nil {
		req.OnIssued(info.ID)
	}
	go e.drive(wr)
	return wr, nil
}

// drive runs the script via the executor and settles the run. The
// goroutine owns the executor invocation and is the only writer to
// wr.result.
func (e *Engine) drive(wr *WorkerRun) {
	sink := wr.eventSink()

	// Drain signal-driven cancel: if the input signal fires before
	// the executor returns, cancel the executor context.
	go func() {
		select {
		case <-wr.ctx.Done():
			wr.Cancel("input signal aborted")
		case <-wr.disposed:
			return
		}
	}()

	// Defer reapChildren so children are cleaned up regardless of
	// settle path.
	defer wr.reapChildren("run settled")

	result := e.executor.Execute(wr.ctx, wr.script, wr.args, wr.info, sink, wr.parent, Limits{
		MaxConcurrentAgents: e.cfg.MaxConcurrentAgents,
		MaxTotalAgents:      wr.maxTotalAgents,
		MaxItemsPerCall:     wr.maxItemsPerCall,
		SyncTimeoutMs:       e.cfg.SyncTimeoutMs,
		Provider:            wr.defaultProvider(),
	})
	wr.settleResult(result, wr.scriptErr)
}

// fireGraceSettle is invoked by the grace timer (or Dispose's
// first-pass grace expiry) to force-settle the run with
// stopReason=canceled. The agentStart count is the
// terminate-path fallback (matches dsh host.ts:194-204).
func (e *Engine) fireGraceSettle(wr *WorkerRun) {
	wr.settleResult(workflow.WorkflowResult{
		StopReason:    workflow.StopReasonCancelled,
		AgentsStarted: wr.children.Started(),
	}, nil)
}

// Engine-emitted event sink (sink impl).
type engineSink struct {
	emits *cordis.Context
	info  workflow.WorkflowRunInfo
}

func (s *engineSink) OnPhase(title string) {
	workflow.EmitWorkflowEvent(s.emits, "workflow/phase",
		workflow.PhasePayload{Info: s.info, Title: title})
}

func (s *engineSink) OnLog(message string) {
	workflow.EmitWorkflowEvent(s.emits, "workflow/log",
		workflow.LogPayload{Info: s.info, Message: message})
}

func (s *engineSink) OnAgentStart(seq int, label, phase, childID string) {
	workflow.EmitWorkflowEvent(s.emits, "workflow/agent-start",
		workflow.AgentStartPayload{Info: s.info, Agent: workflow.WorkflowAgentInfo{
			Seq: seq, Label: label, Phase: phase, ChildID: childID,
		}})
}

func (s *engineSink) OnAgentEnd(seq int, label, phase, childID string, outcome workflow.WorkflowAgentOutcome) {
	workflow.EmitWorkflowEvent(s.emits, "workflow/agent-end",
		workflow.AgentEndPayload{Info: s.info, Agent: workflow.WorkflowAgentEndInfo{
			Seq: seq, Label: label, Phase: phase, ChildID: childID, Outcome: outcome,
		}})
}

func (e *Engine) eventSinkFor(info workflow.WorkflowRunInfo) EventSink {
	return &engineSink{emits: e.emits, info: info}
}

// validateMetaForEngine is a thin re-export so the engine file
// owns the meta validation entry. The seam-side ValidateMeta lives
// in core/workflow-runtime (used by tool-ralph).
func validateMetaForEngine(meta workflow.WorkflowMeta) error {
	if meta.Name == "" {
		return workflow.NewWorkflowError(workflow.ErrCodeMetaInvalid, "invalid meta: meta.name must be a non-empty string")
	}
	if meta.Description == "" {
		return workflow.NewWorkflowError(workflow.ErrCodeMetaInvalid, "invalid meta: meta.description must be a non-empty string")
	}
	for i, p := range meta.Phases {
		if p.Title == "" {
			return workflow.NewWorkflowError(workflow.ErrCodeMetaInvalid,
				fmt.Sprintf("invalid meta: meta.phases[%d].title must be a non-empty string", i))
		}
	}
	return nil
}

// runIDCounter is a process-local atomic counter for run id minting.
// We don't use UUIDs to keep allocations cheap.
var (
	runIDMu  sync.Mutex
	runIDSeq uint64
)

func newRunID() workflow.WorkflowRunId {
	runIDMu.Lock()
	defer runIDMu.Unlock()
	runIDSeq++
	return workflow.WorkflowRunId(fmt.Sprintf("wfr-%d-%d", time.Now().UnixNano(), runIDSeq))
}
