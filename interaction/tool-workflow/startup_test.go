package toolworkflow

import (
	"context"
	"testing"
	"time"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	"go-harness/core/session"
	"go-harness/core/tools"
	wf "go-harness/core/workflow"
	ww "go-harness/core/workflow-worker"
	"gocordis/cordis"
)

type immediateExecutor struct{}

func (immediateExecutor) Execute(context.Context, string, any, wf.WorkflowRunInfo, ww.EventSink, any, ww.Limits) wf.WorkflowResult {
	return wf.WorkflowResult{StopReason: wf.StopReasonCompleted}
}

type gatedEngine struct {
	wf.WorkflowEngine
	entered, held, issued chan struct{}
}

func (e gatedEngine) Start(req wf.StartRequest) (wf.WorkflowRun, error) {
	close(e.entered)
	<-e.held
	record := req.OnIssued
	req.OnIssued = func(id wf.WorkflowRunId) { close(e.issued); record(id) }
	return e.WorkflowEngine.Start(req)
}

func TestBackgroundStartDuringAgentDisposal(t *testing.T) {
	tool, _, registry, p, agents := newBackgroundFixture(t)
	c := p.ctx
	agents.RegisterForTest("other", &stubAgent{id: "other", ctx: c})
	store := session.NewStore(c)
	s := store.Prepare(p.id, session.PrepareOptions{})
	e := gatedEngine{ww.NewEngine(ww.Config{}, nil, immediateExecutor{}), make(chan struct{}), make(chan struct{}), make(chan struct{})}
	tool.engine = e
	// Hold sched until the starter is committed to synchronous recording.
	// The next listener enters disposeOwned before sched can be released.
	_, err := cordis.OnWithOptions(c, agent.AgentDisposed, cordis.ListenerOptions{Prepend: true, Global: true}, func(v agent.DisposedPayload) {
		if v.AgentID == "other" {
			close(e.held)
			<-e.issued
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 2)
	go func() { <-e.entered; finished <- agents.Dispose("other") }()
	go func() {
		value, err := tool.execute(backgroundArgs(), tools.RunContext{AgentID: p.id, Session: s})
		if err == nil {
			id := jobs.JobID(value.(map[string]any)["jobId"].(string))
			var snap jobs.JobSnapshot
			snap, err = registry.Wait(id, nil, p)
			if err == nil && (snap.Status != jobs.JobStatusCompleted || snap.OwnerSession != p.id) {
				t.Errorf("unexpected job %+v", snap)
			}
		}
		finished <- err
	}()
	deadline := time.After(3 * time.Second)
	for range 2 {
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-deadline:
			t.Fatal("background startup and Agent disposal did not both return")
		}
	}
	checkLog(t, s, "run-start", "run-end")
	_ = c.Dispose()
}

func TestBackgroundSecondSessionDuringStartup(t *testing.T) {
	tool, _, registry, a, agents := newBackgroundFixture(t)
	b := &stubAgent{id: "second", ctx: a.ctx}
	agents.RegisterForTest(b.id, b)
	store := session.NewStore(a.ctx)
	first := store.Prepare(a.id, session.PrepareOptions{})
	second := store.Prepare(b.id, session.PrepareOptions{})
	engine := ww.NewEngine(ww.Config{}, nil, immediateExecutor{})
	gate := gatedEngine{engine, make(chan struct{}), make(chan struct{}), make(chan struct{})}
	tool.engine = gate
	other := *tool
	other.engine = engine
	run := func(tool *workflowTool, p *stubAgent, s *session.Session) <-chan error {
		done := make(chan error, 1)
		go func() {
			value, err := tool.execute(backgroundArgs(), tools.RunContext{AgentID: p.id, Session: s})
			if err == nil {
				id := jobs.JobID(value.(map[string]any)["jobId"].(string))
				_, err = registry.Wait(id, &jobs.WaitOption{TimeoutMs: 2000}, p)
			}
			done <- err
		}()
		return done
	}
	deadline := time.After(4 * time.Second)
	wait := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-deadline:
			t.Fatal("session blocked during background startup")
		}
	}
	pending := run(tool, a, first)
	select {
	case <-gate.entered:
	case <-deadline:
		t.Fatal("first starter did not enter")
	}
	wait(run(&other, b, second))
	checkLog(t, second, "run-start", "run-end")
	checkLog(t, first)
	close(gate.held)
	wait(pending)
	checkLog(t, first, "run-start", "run-end")
	for _, p := range []*stubAgent{a, b} {
		list := registry.List(p)
		if len(list) != 1 || list[0].OwnerSession != p.id || list[0].Status != jobs.JobStatusCompleted {
			t.Fatal(list)
		}
	}
	_ = a.ctx.Dispose()
}
