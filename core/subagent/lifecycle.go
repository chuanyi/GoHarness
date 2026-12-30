// Lifecycle-edge publication for continuable Activation epochs (the Go
// port of dsh-subagent/lifecycle.ts, activation half): observers see the
// same start/end vocabulary as a one-shot run, so a child's start and
// settlement remain observable without exposing whether the manager
// materialized, woke, or cold-resumed it. Creation failure before
// residency emits no lifecycle edge.
package subagent

import (
	"encoding/json"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
	"go-harness/util/wire"
)

// activationTerminal is how one Activation's residency epoch ended, as
// both the terminal lifecycle edge and the manager's own parent delivery
// report it (dsh ActivationTerminal).
type activationTerminal struct {
	stopReason string
	output     []llm.ContentBlock
}

// activationObserver publishes one residency epoch's start/end pair (dsh
// ActivationObserver, package-private — the continuation manager is the
// only consumer).
type activationObserver struct {
	runtime  *Runtime
	identity RunInfo
	parent   agent.Agent
	// boundary is the session event length at epoch start: the epoch's
	// telemetry comes from the suffix it actually produced, never the
	// whole session (a cold resume replays earlier turns).
	boundary int
	captured activationTerminal
}

// newActivationObserver builds the observer for one epoch.
func newActivationObserver(r *Runtime, provider, childID string, parent agent.Agent) *activationObserver {
	return &activationObserver{
		runtime:  r,
		identity: RunInfo{RunID: newUUID(), Provider: provider, ID: childID, Local: true},
		parent:   parent,
		captured: activationTerminal{stopReason: StopReasonCompleted},
	}
}

// start publishes the start edge once the epoch is resident.
func (o *activationObserver) start(child agent.Agent) {
	o.boundary = len(child.Session().Events())
	o.runtime.emitRunStart(o.identity, o.parent)
}

// capture snapshots the child-dependent terminal facts while the child is
// still registered, because handle disposal unregisters it.
func (o *activationObserver) capture(child agent.Agent) {
	own := child.Session().Events()[o.boundary:]
	output := FinalAssistantOutput(own)
	o.captured = activationTerminal{stopReason: epochStopReason(own)}
	if output != nil {
		o.captured.output = output
	}
}

// terminal resolves the terminal facts settle will publish, without
// publishing them. A teardown failure overrides the epoch's own outcome
// and withholds its output: an answer this harness could not durably
// release is not a result.
func (o *activationObserver) terminal(failure error) activationTerminal {
	if failure != nil {
		return activationTerminal{stopReason: StopReasonError}
	}
	return o.captured
}

// settle publishes the terminal edge exactly once, pairing this epoch's
// start, after the disposal outcome is known.
func (o *activationObserver) settle(failure error) {
	terminal := o.terminal(failure)
	end := RunEndInfo{
		RunID:      o.identity.RunID,
		Provider:   o.identity.Provider,
		ID:         o.identity.ID,
		Local:      o.identity.Local,
		StopReason: terminal.stopReason,
	}
	if len(terminal.output) > 0 {
		end.LastAssistantMessage = terminal.output
	}
	o.runtime.emitRunEnd(end, o.parent)
}

// epochStopReason is why this child's epoch ended (dsh epochStopReason):
// the child's own log is authoritative — teardown succeeding says nothing
// about whether the model errored, hit its token ceiling, or was
// canceled. A recorded failure still wins over a cancellation.
//
// Go adaptation: the loop records turn/end reasons as plain strings and
// claims its inbox synchronously, so there is no dropped-unrun accounting
// turn; a cancellation with no recorded reason resolves error, which never
// overstates success.
func epochStopReason(events []session.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "turn/end" {
			continue
		}
		var d struct {
			Reason string `json:"reason"`
		}
		raw, err := losslessjson.Marshal(events[i].Data)
		if err != nil || json.Unmarshal(raw, &d) != nil {
			continue
		}
		switch d.Reason {
		case "completed":
			return StopReasonCompleted
		case "max-tokens":
			return StopReasonMaxTokens
		case wire.Canceled:
			return StopReasonAborted
		case "error":
			return StopReasonError
		default:
			// 不可命名的结束按失败报告，而不是把失败的工作报成成功。
			return StopReasonError
		}
	}
	return StopReasonCompleted
}
