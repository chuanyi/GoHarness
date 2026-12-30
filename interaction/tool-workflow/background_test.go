package toolworkflow

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	jobs_local "go-harness/core/jobs-local"
	"go-harness/core/tools"
	wf "go-harness/core/workflow"
)

type stubAgent struct {
	agent.Agent
	id  string
	ctx *cordis.Context
}

func (a *stubAgent) ID() string                                   { return a.id }
func (a *stubAgent) Ctx() *cordis.Context                         { return a.ctx }
func (a *stubAgent) Cancel() error                                { return nil }
func (a *stubAgent) CancelWithCause(agent.AgentCancelCause) error { return a.Cancel() }

// fakeRun is a workflow run the test settles by hand.
type fakeRun struct {
	id      wf.WorkflowRunId
	meta    wf.WorkflowMeta
	result  chan wf.WorkflowResult
	mu      sync.Mutex
	cancels []string
	settled *wf.WorkflowResult
}

func (r *fakeRun) ID() wf.WorkflowRunId  { return r.id }
func (r *fakeRun) Meta() wf.WorkflowMeta { return r.meta }
func (r *fakeRun) Result() wf.WorkflowResult {
	res := <-r.result
	r.mu.Lock()
	r.settled = &res
	r.mu.Unlock()
	return res
}
func (r *fakeRun) Cancel(reason string) {
	r.mu.Lock()
	r.cancels = append(r.cancels, reason)
	r.mu.Unlock()
	select {
	case r.result <- wf.WorkflowResult{StopReason: wf.StopReasonCancelled}:
	default:
	}
}
func (r *fakeRun) Dispose() error { return nil }

// fakeEngine emits phase/log right inside Start, before returning — the
// earliest a Go engine could publish — so the mirror must already be
// attached through OnIssued.
type fakeEngine struct {
	ctx    *cordis.Context
	run    *fakeRun
	parent any
	signal bool
	err    error
	preset *wf.WorkflowResult
}

func (e *fakeEngine) Start(req wf.StartRequest) (wf.WorkflowRun, error) {
	if e.err != nil {
		return nil, e.err
	}
	e.parent = req.Parent
	e.signal = req.Signal != nil
	e.run = &fakeRun{id: "wf-run-1", meta: req.Meta, result: make(chan wf.WorkflowResult, 1)}
	if e.preset != nil {
		e.run.result <- *e.preset
	}
	if req.OnIssued != nil {
		req.OnIssued(e.run.id)
	}
	info := wf.WorkflowRunInfo{ID: e.run.id, Meta: req.Meta}
	cordis.Emit(e.ctx, wf.Phase, wf.PhasePayload{Info: info, Title: "scan"})
	cordis.Emit(e.ctx, wf.Log, wf.LogPayload{Info: info, Message: "found 3 files"})
	return e.run, nil
}

func newBackgroundFixture(t *testing.T) (*workflowTool, *fakeEngine, *jobs_local.LocalJobRegistry, *stubAgent, *agent.AgentRegistry) {
	t.Helper()
	ctx := cordis.New()
	agents := agent.NewRegistry(ctx)
	if _, err := ctx.Provide("agents", agents, nil); err != nil {
		t.Fatal(err)
	}
	registry := jobs_local.NewLocalRegistry(ctx, agents, jobs_local.Config{})
	if _, err := ctx.Provide(jobs.ServiceName, registry, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(registry.AttachController("tool-jobs"))
	parent := &stubAgent{id: "root-1", ctx: ctx}
	agents.RegisterForTest(parent.id, parent)
	engine := &fakeEngine{ctx: ctx}
	mirror := newRecordMirror()
	mirror.install(ctx)
	tool := &workflowTool{ctx: ctx, cfg: resolveConfig(nil), engine: engine, rec: newRecorder(), mirror: mirror}
	installRecorderListeners(ctx, tool.rec)
	return tool, engine, registry, parent, agents
}

func backgroundArgs() map[string]any {
	return map[string]any{
		"script":            "phase('scan'); return 1",
		"meta":              map[string]any{"name": "audit", "description": "d"},
		"run_in_background": true,
	}
}

// TestBackgroundRunIsOwnedJobWithLiveProgress pins dsh startBackgroundRun
// + record mirror: the run registers as a `workflow` job owned by the
// calling agent, phase/log land in the ring as log narration with the
// phase as progress, and the completed run's rendered value is the job
// result the model reads once.
func TestBackgroundRunIsOwnedJobWithLiveProgress(t *testing.T) {
	tool, engine, registry, parent, _ := newBackgroundFixture(t)
	value, err := tool.execute(backgroundArgs(), tools.RunContext{AgentID: parent.id})
	if err != nil {
		t.Fatal(err)
	}
	v := value.(map[string]any)
	if v["kind"] != "background" || v["runId"] != "wf-run-1" {
		t.Fatalf("value = %v", v)
	}
	if engine.parent != agent.Agent(parent) || engine.signal {
		t.Fatalf("background run must carry the parent and no tool-step signal (parent=%v signal=%v)", engine.parent, engine.signal)
	}
	id := jobs.JobID(v["jobId"].(string))
	snap, err := registry.Get(id, parent)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Kind != "workflow" || snap.Label != "audit" || snap.OwnerSession != parent.id || snap.Progress != "scan" {
		t.Fatalf("snapshot = %+v", snap)
	}
	at, _ := registry.ReadAt(id, 0, parent)
	var narration strings.Builder
	for _, c := range at.Chunks {
		if c.Channel != jobs.ChannelLog {
			t.Fatalf("mirror chunk on channel %q", c.Channel)
		}
		narration.WriteString(c.Text)
	}
	if narration.String() != "▸ scan\nfound 3 files\n" {
		t.Fatalf("narration = %q", narration.String())
	}

	engine.run.result <- wf.WorkflowResult{StopReason: wf.StopReasonCompleted, Value: map[string]any{"n": 3}, AgentsStarted: 1}
	if _, err := registry.Wait(id, &jobs.WaitOption{TimeoutMs: 2000}, parent); err != nil {
		t.Fatal(err)
	}
	read, err := registry.Read(id, parent)
	if err != nil {
		t.Fatal(err)
	}
	want := "workflow \"audit\" completed (1 agent).\nReturn value:\n{\n  \"n\": 3\n}"
	if read.Result != want || read.Snapshot.Detail != "1 agent" {
		t.Fatalf("result = %q detail = %q", read.Result, read.Snapshot.Detail)
	}
	blocks, _ := renderValue(backgroundArgs(), value, 50000)
	if !strings.Contains(blocks[0].Text, "started in the background as job "+string(id)) {
		t.Fatalf("render = %q", blocks[0].Text)
	}
}

// TestBackgroundRunCancelledByOwnerDisposal: the run belongs to the job,
// so the owner's teardown is what cancels it.
func TestBackgroundRunCancelledByOwnerDisposal(t *testing.T) {
	tool, engine, registry, parent, agents := newBackgroundFixture(t)
	value, err := tool.execute(backgroundArgs(), tools.RunContext{AgentID: parent.id})
	if err != nil {
		t.Fatal(err)
	}
	id := jobs.JobID(value.(map[string]any)["jobId"].(string))
	if err := agents.Dispose(parent.id); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		engine.run.mu.Lock()
		n := len(engine.run.cancels)
		engine.run.mu.Unlock()
		_, gone := registry.Get(id, parent)
		if n == 1 && errors.Is(gone, jobs.ErrJobNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owner disposal did not cancel+drop the run (cancels=%d)", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestBackgroundEngineRejectionRegistersNothing: a synchronous engine
// rejection surfaces as the tool error and leaves no job behind.
func TestBackgroundEngineRejectionRegistersNothing(t *testing.T) {
	tool, engine, registry, parent, _ := newBackgroundFixture(t)
	engine.err = wf.NewWorkflowError(wf.ErrCodeInvalidArgument, "meta invalid")
	if _, err := tool.execute(backgroundArgs(), tools.RunContext{AgentID: parent.id}); err == nil || !strings.Contains(err.Error(), "meta invalid") {
		t.Fatalf("err = %v", err)
	}
	if got := registry.List(parent); len(got) != 0 {
		t.Fatalf("jobs after rejection = %+v", got)
	}
}

// TestForegroundNonCompletedIsToolError pins dsh stopReasonError.
func TestForegroundNonCompletedIsToolError(t *testing.T) {
	tool, engine, _, parent, _ := newBackgroundFixture(t)
	args := backgroundArgs()
	delete(args, "run_in_background")
	engine.preset = &wf.WorkflowResult{StopReason: wf.StopReasonError, Error: "boom"}
	if _, err := tool.execute(args, tools.RunContext{AgentID: parent.id}); err == nil || err.Error() != "workflow run failed: boom" {
		t.Fatalf("err = %v", err)
	}
}
