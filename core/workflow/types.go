// Package workflow is the Go port of @deepseek-ai/dsh-workflow: the
// capability seam that exposes ctx.workflowEngine plus the workflow/*
// lifecycle events. This package is seam only — it never imports goja;
// the script runtime lives in core/workflow-runtime/ and the worker
// engine lives in core/workflow-worker/.
package workflow

// WorkflowRunId brands a string as one workflow run's identity. dsh
// equivalents: packages/workflow/workflow/src/types.ts WorkflowRunId
// (a Branded<string>).
type WorkflowRunId string

// String returns the underlying id (dsh uses brand helpers; Go just unwraps).
func (id WorkflowRunId) String() string { return string(id) }

// WorkflowStopReason is the closed union of reasons a run settled on.
// dsh: packages/workflow/workflow/src/types.ts WorkflowStopReason
// (closed union — consumers may exhaust).
type WorkflowStopReason string

const (
	// StopReasonCompleted means the script ran to its final return.
	StopReasonCompleted WorkflowStopReason = "completed"
	// StopReasonCancelled means the run was canceled (caller cancel()
	// or input signal abort).
	StopReasonCancelled WorkflowStopReason = "cancelled" //nolint:misspell
	// StopReasonError means the script threw, a fatal WorkflowError
	// propagated, or the result failed materialization.
	StopReasonError WorkflowStopReason = "error"
)

// WorkflowAgentOutcome is the closed union of outcomes for one agent() call.
// dsh: packages/workflow/workflow/src/types.ts WorkflowAgentOutcome.
type WorkflowAgentOutcome string

const (
	// AgentOutcomeCompleted means the child ran to its final result.
	AgentOutcomeCompleted WorkflowAgentOutcome = "completed"
	// AgentOutcomeFailed means the child failed for its own reasons
	// (the script sees null — distinct from a fatal AGENT_RESULT).
	AgentOutcomeFailed WorkflowAgentOutcome = "failed"
	// AgentOutcomeCancelled means the call was canceled before
	// publication (engine termination path).
	AgentOutcomeCancelled WorkflowAgentOutcome = "cancelled" //nolint:misspell
)

// WorkflowMeta is the script's identity block, validated by the engine
// before the body runs (dsh WorkflowMeta). name and description are
// required; the rest is optional annotation.
type WorkflowMeta struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	WhenToUse   string          `json:"whenToUse,omitempty"`
	Phases      []WorkflowPhase `json:"phases,omitempty"`
}

// WorkflowPhase is one phase declared in meta.phases (progress
// vocabulary only — phases group agents in observers/UIs; they impose
// no execution structure).
type WorkflowPhase struct {
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// WorkflowRunInfo is the identity snapshot carried by every workflow/*
// event (dsh WorkflowRunInfo). Held as borrowed immutable data, never
// the live run.
type WorkflowRunInfo struct {
	ID   WorkflowRunId `json:"id"`
	Meta WorkflowMeta  `json:"meta"`
}

// WorkflowAgentInfo is one agent() call's identity within a run, the
// workflow/agent-start payload (dsh WorkflowAgentInfo).
type WorkflowAgentInfo struct {
	Seq     int    `json:"seq"`
	Label   string `json:"label"`
	Phase   string `json:"phase,omitempty"`
	ChildID string `json:"childId"` // SessionId branded to string here.
}

// WorkflowAgentEndInfo extends WorkflowAgentInfo with the call's
// outcome — the workflow/agent-end payload (dsh WorkflowAgentEndInfo).
type WorkflowAgentEndInfo struct {
	Seq     int                  `json:"seq"`
	Label   string               `json:"label"`
	Phase   string               `json:"phase,omitempty"`
	ChildID string               `json:"childId"`
	Outcome WorkflowAgentOutcome `json:"outcome"`
}

// WorkflowResultInfo is the settled run's outcome as event data, the
// workflow/end payload (dsh WorkflowResultInfo). Deliberately WITHOUT
// the result value — a listener observing outcomes must not receive a
// mutable alias of the caller's result value; a consumer that needs the
// value holds the run and awaits run.Result().
type WorkflowResultInfo struct {
	StopReason    WorkflowStopReason `json:"stopReason"`
	Error         string             `json:"error,omitempty"`
	AgentsStarted int                `json:"agentsStarted"`
}
