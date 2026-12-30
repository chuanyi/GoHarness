package workflow

import "gocordis/cordis"

// Six workflow/* events. dsh declares these with multi-arg signatures
// `(info, ...)`. Go's NewEmitEvent takes one typed payload, so we wrap
// the (info, ...) tuple in a payload struct. Wire shapes are
// byte-equivalent — the JSON tag names match dsh's TypeScript field
// names exactly.
var (
	// Start fires when the script's meta block has been validated and
	// the body is about to execute (dsh workflow/start).
	Start = cordis.NewEmitEvent[StartPayload]("workflow/start")
	// Phase fires when the script entered a phase (a phase(title) call).
	// dsh: workflow/phase.
	Phase = cordis.NewEmitEvent[PhasePayload]("workflow/phase")
	// Log fires when the script emitted a narration line (log(message)).
	// dsh: workflow/log.
	Log = cordis.NewEmitEvent[LogPayload]("workflow/log")
	// AgentStart fires when one agent() call established a published
	// child run; paired with AgentEnd by agent.seq. A call that never
	// receives a published run from the provider emits neither event.
	// dsh: workflow/agent-start.
	AgentStart = cordis.NewEmitEvent[AgentStartPayload]("workflow/agent-start")
	// AgentEnd fires when one agent() call settled (clean result,
	// child failure, or run cancellation). Paired with AgentStart by
	// agent.seq, exactly once per started call on every stop path —
	// on an engine termination path (a worker killed past its grace)
	// the end is engine-synthesized with Outcome="canceled".
	// dsh: workflow/agent-end.
	AgentEnd = cordis.NewEmitEvent[AgentEndPayload]("workflow/agent-end")
	// End fires when a workflow run settled (any stop reason). Fired
	// when WorkflowRun.Result resolves. Paired with Start.
	// dsh: workflow/end.
	End = cordis.NewEmitEvent[EndPayload]("workflow/end")
)

// StartPayload is the workflow/start event body.
type StartPayload struct {
	Info WorkflowRunInfo `json:"-"`
}

// PhasePayload is the workflow/phase event body.
type PhasePayload struct {
	Info  WorkflowRunInfo `json:"-"`
	Title string          `json:"title"`
}

// LogPayload is the workflow/log event body.
type LogPayload struct {
	Info    WorkflowRunInfo `json:"-"`
	Message string          `json:"message"`
}

// AgentStartPayload is the workflow/agent-start event body.
type AgentStartPayload struct {
	Info  WorkflowRunInfo   `json:"-"`
	Agent WorkflowAgentInfo `json:"agent"`
}

// AgentEndPayload is the workflow/agent-end event body.
type AgentEndPayload struct {
	Info  WorkflowRunInfo      `json:"-"`
	Agent WorkflowAgentEndInfo `json:"agent"`
}

// EndPayload is the workflow/end event body.
type EndPayload struct {
	Info   WorkflowRunInfo    `json:"-"`
	Result WorkflowResultInfo `json:"result"`
}

// AllEventNames is the closed set of workflow/* event names — useful
// for contract-dump tests.
var AllEventNames = []string{
	"workflow/start",
	"workflow/phase",
	"workflow/log",
	"workflow/agent-start",
	"workflow/agent-end",
	"workflow/end",
}
