package toolworkflow

import (
	"maps"
	"slices"

	"gocordis/cordis"

	"go-harness/core/session"
	wf "go-harness/core/workflow"
)

// 4 session event payload shapes — byte-equivalent to dsh
// tool-workflow/src/types.ts:14-39. JSON tag names match the wire.
//
// All four are LOG-ONLY (no replay state); the conversation fold in
// ui-workflow-run reads them to render the run panel.

type runStartData struct {
	RunID string `json:"runId"`
	Name  string `json:"name"`
}

type agentStartData struct {
	RunID   string `json:"runId"`
	Seq     int    `json:"seq"`
	Label   string `json:"label"`
	Phase   string `json:"phase,omitempty"`
	ChildID string `json:"childId"`
}

type agentEndData struct {
	RunID   string                  `json:"runId"`
	Seq     int                     `json:"seq"`
	Outcome wf.WorkflowAgentOutcome `json:"outcome"`
}

type runEndData struct {
	RunID      string                `json:"runId"`
	StopReason wf.WorkflowStopReason `json:"stopReason"`
}

// Run state belongs exclusively to the Cordis scheduler. Tool-side
// boundaries enter the same reentrant scheduler as agent notifications
// before touching state. Append can then dispatch without a second lock.
type recorder struct {
	ctx    *cordis.Context
	active map[string]*recording
}

type recording struct {
	closing bool
	sess    *session.Session
	agents  map[int]bool // present after start, true after end
}

// Private synchronous event. Multiple instances can share a tree.
type boundary struct {
	owner  *recorder
	sess   *session.Session
	start  *runStartData
	finish *runEndData
}

var recorderBoundary = cordis.NewEmitEvent[boundary]("tool-workflow/recorder-boundary")

func newRecorder() *recorder { return &recorder{active: make(map[string]*recording)} }

func (r *recorder) recordStart(sess *session.Session, data runStartData) {
	if sess != nil {
		cordis.Emit(r.ctx, recorderBoundary, boundary{owner: r, sess: sess, start: &data})
	}
}

func (r *recorder) recordFinish(sess *session.Session, data runEndData) {
	if sess != nil {
		cordis.Emit(r.ctx, recorderBoundary, boundary{owner: r, sess: sess, finish: &data})
	}
}

func (r *recorder) onBoundary(b boundary) {
	if b.owner != r {
		return
	}
	if d := b.start; d != nil {
		if r.active[d.RunID] != nil {
			return
		}
		run := &recording{sess: b.sess, agents: make(map[int]bool)}
		r.active[d.RunID] = run
		r.append(run, d.RunID, "run-start", *d)
		return
	}
	d := b.finish
	if run := r.active[d.RunID]; run != nil && !run.closing && run.sess == b.sess {
		// Reserve finish before any reentrant Append.
		run.closing = true
		// Dispose can return while canceled children are still entering
		// AgentEnd. Close only outstanding calls at the run boundary
		// (workflow.AgentEnd termination contract). Real outcomes already
		// recorded win; later callbacks cannot reopen the run.
		for _, seq := range slices.Sorted(maps.Keys(run.agents)) {
			if !run.agents[seq] {
				r.append(run, d.RunID, "agent-end", agentEndData{RunID: d.RunID, Seq: seq, Outcome: wf.AgentOutcomeCancelled})
				if r.active[d.RunID] != run {
					return
				} // disposed or append failed
			}
		}
		delete(r.active, d.RunID)
		r.append(run, d.RunID, "run-end", *d)
	}
}

// Preserve best-effort recording on append failure without retaining
// failed runs or removing a replacement on reentry.
func (r *recorder) append(run *recording, id, kind string, data any) {
	defer func() {
		if recover() != nil && r.active[id] == run {
			delete(r.active, id)
		}
	}()
	run.sess.Append("tool-workflow/"+kind, data)
}

func installRecorderListeners(ctx *cordis.Context, r *recorder) {
	r.ctx = ctx
	opts := cordis.ListenerOptions{Global: true}
	_, _ = cordis.OnWithOptions(ctx, recorderBoundary, opts, r.onBoundary)
	_, _ = cordis.OnWithOptions(ctx, session.SessionDisposed, opts, func(p session.DisposedPayload) {
		for id, run := range r.active {
			if run.sess.ID() == p.SessionID {
				delete(r.active, id)
			}
		}
	})
	_, _ = cordis.OnWithOptions(ctx, wf.AgentStart, opts, func(p wf.AgentStartPayload) {
		id, a := string(p.Info.ID), p.Agent
		run := r.active[id]
		if run == nil || run.closing {
			return
		}
		if _, seen := run.agents[a.Seq]; seen {
			return
		}
		run.agents[a.Seq] = false
		r.append(run, id, "agent-start", agentStartData{RunID: id, Seq: a.Seq, Label: a.Label, Phase: a.Phase, ChildID: a.ChildID})
	})
	_, _ = cordis.OnWithOptions(ctx, wf.AgentEnd, opts, func(p wf.AgentEndPayload) {
		id, a := string(p.Info.ID), p.Agent
		run := r.active[id]
		if run == nil || run.closing {
			return
		}
		if ended, started := run.agents[a.Seq]; !started || ended {
			return
		}
		run.agents[a.Seq] = true
		r.append(run, id, "agent-end", agentEndData{RunID: id, Seq: a.Seq, Outcome: a.Outcome})
	})
}
