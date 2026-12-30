package toolworkflow

import (
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/jobs"
	wf "go-harness/core/workflow"
)

// recordMirror is the live-progress mirror for background runs (dsh
// tool-workflow/src/record.ts): it streams the engine's workflow/phase,
// workflow/log and member lifecycle events into the owning job's ring
// as `log` chunks — observer-only narration the model's job_output
// never renders — and keeps the job's progress line on the current
// phase. Appends against a settled job drop inside the registry.
type recordMirror struct {
	mu     sync.Mutex
	active map[wf.WorkflowRunId]jobs.JobHandle
}

func newRecordMirror() *recordMirror {
	return &recordMirror{active: map[wf.WorkflowRunId]jobs.JobHandle{}}
}

// start routes a run's progress events into a job's ring. Call before
// the run publishes its first event (StartRequest.OnIssued).
func (m *recordMirror) start(id wf.WorkflowRunId, job jobs.JobHandle) {
	m.mu.Lock()
	m.active[id] = job
	m.mu.Unlock()
}

// stop drops a settled or abandoned run. Idempotent.
func (m *recordMirror) stop(id wf.WorkflowRunId) {
	m.mu.Lock()
	delete(m.active, id)
	m.mu.Unlock()
}

func (m *recordMirror) job(id wf.WorkflowRunId) jobs.JobHandle {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active[id]
}

// install subscribes the engine's events once per plugin.
func (m *recordMirror) install(ctx *cordis.Context) {
	opts := cordis.ListenerOptions{Global: true}
	_, _ = cordis.OnWithOptions(ctx, wf.Phase, opts, func(p wf.PhasePayload) {
		if job := m.job(p.Info.ID); job != nil {
			job.UpdateProgress(p.Title)
			job.Append("▸ "+p.Title+"\n", jobs.ChannelLog)
		}
	})
	_, _ = cordis.OnWithOptions(ctx, wf.Log, opts, func(p wf.LogPayload) {
		if job := m.job(p.Info.ID); job != nil {
			job.Append(p.Message+"\n", jobs.ChannelLog)
		}
	})
	_, _ = cordis.OnWithOptions(ctx, wf.AgentStart, opts, func(p wf.AgentStartPayload) {
		if job := m.job(p.Info.ID); job != nil {
			job.Append(fmt.Sprintf("agent #%d %s started\n", p.Agent.Seq, p.Agent.Label), jobs.ChannelLog)
		}
	})
	_, _ = cordis.OnWithOptions(ctx, wf.AgentEnd, opts, func(p wf.AgentEndPayload) {
		if job := m.job(p.Info.ID); job != nil {
			job.Append(fmt.Sprintf("agent #%d %s\n", p.Agent.Seq, p.Agent.Outcome), jobs.ChannelLog)
		}
	})
}
