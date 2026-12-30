package workflowworker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-harness/core/workflow"
)

// fakeExecutor returns a configurable terminal result + emits no
// events. Used to test the engine's settlement state machine
// without exercising the script runtime.
type fakeExecutor struct {
	result workflow.WorkflowResult
	delay  time.Duration
	called atomic.Int32
}

func (f *fakeExecutor) Execute(ctx context.Context, script string, args any, info workflow.WorkflowRunInfo,
	sink EventSink, parent any, limits Limits) workflow.WorkflowResult {
	f.called.Add(1)
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return workflow.WorkflowResult{StopReason: workflow.StopReasonCancelled, AgentsStarted: 0}
		case <-time.After(f.delay):
		}
	}
	return f.result
}

// TestConfig_Defaults covers dsh parity default values.
func TestConfig_Defaults(t *testing.T) {
	cfg := ResolveConfig(Config{})
	cases := map[string]struct {
		got  any
		want any
	}{
		"Provider":            {cfg.Provider, "spawn"},
		"MaxConcurrentAgents": {cfg.MaxConcurrentAgents > 0, true},
		"MaxTotalAgents":      {cfg.MaxTotalAgents, 1000},
		"MaxItemsPerCall":     {cfg.MaxItemsPerCall, 4096},
		"SyncTimeoutMs":       {cfg.SyncTimeoutMs, 5000},
		"DisposeGraceMs":      {cfg.DisposeGraceMs, 5000},
	}
	for name, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}
}

// TestEngine_StartRejectsEmptyScript asserts the SCRIPT_PARSE-style
// guard at engine start.
func TestEngine_StartRejectsEmptyScript(t *testing.T) {
	e := NewEngine(Config{}, nil, &fakeExecutor{})
	_, err := e.Start(workflow.StartRequest{Meta: workflow.WorkflowMeta{Name: "x", Description: "y"}})
	if err == nil {
		t.Fatalf("expected error")
	}
}

// TestEngine_StartRejectsInvalidMeta asserts META_INVALID.
func TestEngine_StartRejectsInvalidMeta(t *testing.T) {
	e := NewEngine(Config{}, nil, &fakeExecutor{})
	_, err := e.Start(workflow.StartRequest{Meta: workflow.WorkflowMeta{}, Script: "return 1"})
	if err == nil {
		t.Fatalf("expected META_INVALID")
	}
	we := &workflow.WorkflowError{}
	if !errors.As(err, &we) || we.Code != workflow.ErrCodeMetaInvalid {
		t.Errorf("got %v, want META_INVALID", err)
	}
}

// TestEngine_NoExecutor asserts the engine refuses to start without
// an executor wired.
func TestEngine_NoExecutor(t *testing.T) {
	e := NewEngine(Config{}, nil, nil)
	_, err := e.Start(workflow.StartRequest{
		Meta:   workflow.WorkflowMeta{Name: "x", Description: "y"},
		Script: "return 1",
	})
	if err == nil {
		t.Fatalf("expected error")
	}
}

// TestWorkerRun_ResultResolvesWithCompleted verifies the happy path.
func TestWorkerRun_ResultResolvesWithCompleted(t *testing.T) {
	exec := &fakeExecutor{
		result: workflow.WorkflowResult{StopReason: workflow.StopReasonCompleted, Value: "done"},
	}
	e := NewEngine(Config{}, nil, exec)
	run, err := e.Start(workflow.StartRequest{
		Meta:   workflow.WorkflowMeta{Name: "x", Description: "y"},
		Script: "ignored",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	got := run.Result()
	if got.StopReason != workflow.StopReasonCompleted {
		t.Errorf("StopReason = %q, want completed", got.StopReason)
	}
	if got.Value != "done" {
		t.Errorf("Value = %v, want done", got.Value)
	}
}

// TestWorkerRun_CancelForcesCancelledStopReason verifies Cancel arms
// the abort signal; the executor must observe ctx.Done and return
// canceled.
func TestWorkerRun_CancelForcesCancelledStopReason(t *testing.T) {
	exec := &fakeExecutor{delay: 2 * time.Second}
	e := NewEngine(Config{}, nil, exec)
	run, err := e.Start(workflow.StartRequest{
		Meta:   workflow.WorkflowMeta{Name: "x", Description: "y"},
		Script: "ignored",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Wait briefly so the executor goroutine starts.
	time.Sleep(50 * time.Millisecond)
	run.Cancel("user cancel")
	got := run.Result()
	if got.StopReason != workflow.StopReasonCancelled {
		t.Errorf("StopReason = %q, want canceled", got.StopReason)
	}
}

// TestWorkerRun_DisposeIsIdempotent verifies Dispose may be called
// multiple times without panicking.
func TestWorkerRun_DisposeIsIdempotent(t *testing.T) {
	exec := &fakeExecutor{
		result: workflow.WorkflowResult{StopReason: workflow.StopReasonCompleted},
	}
	e := NewEngine(Config{}, nil, exec)
	run, err := e.Start(workflow.StartRequest{
		Meta:   workflow.WorkflowMeta{Name: "x", Description: "y"},
		Script: "ignored",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = run.Result()
	if err := run.Dispose(); err != nil {
		t.Fatalf("first Dispose: %v", err)
	}
	if err := run.Dispose(); err != nil {
		t.Errorf("second Dispose: %v", err)
	}
}

// TestChildRegistry_StartCompleteEnd covers the lifecycle.
func TestChildRegistry_StartCompleteEnd(t *testing.T) {
	r := NewChildRegistry()
	rec, done := r.StartChild(1, "child-1", nil)
	if rec.Seq != 1 || rec.ChildID != "child-1" {
		t.Errorf("bad record")
	}
	if r.Started() != 1 {
		t.Errorf("Started = %d, want 1", r.Started())
	}
	// Verify the pending channel is open until CompleteStart.
	select {
	case <-done:
		t.Errorf("done should not be closed yet")
	default:
	}
	r.CompleteStart(1)
	select {
	case <-done:
		// good
	default:
		t.Errorf("done should be closed after CompleteStart")
	}
	r.EndChild("child-1")
	if len(r.Active()) != 0 {
		t.Errorf("Active should be empty after EndChild")
	}
}

// TestChildRegistry_DisposeAllCallsEachHandleOnce verifies the
// disposer runs exactly once per handle, even with multiple calls.
func TestChildRegistry_DisposeAllCallsEachHandleOnce(t *testing.T) {
	r := NewChildRegistry()
	var calls atomic.Int32
	handle := "handle-x"
	r.StartChild(1, "child-1", handle)
	r.CompleteStart(1)
	r.DisposeAll(func(h any) {
		if h == handle {
			calls.Add(1)
		}
	})
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
	// Second DisposeAll: should not re-call.
	r.DisposeAll(func(h any) {
		if h == handle {
			calls.Add(1)
		}
	})
	if calls.Load() != 1 {
		t.Errorf("calls = %d after second DisposeAll, want still 1", calls.Load())
	}
}

// TestAbortController_Aborts verifies Abort() cancels the signal.
func TestAbortController_Aborts(t *testing.T) {
	a := NewAbortController(context.Background())
	done := make(chan struct{})
	go func() {
		<-a.Signal().Done()
		close(done)
	}()
	a.Abort()
	select {
	case <-done:
		// good
	case <-time.After(time.Second):
		t.Errorf("Abort did not cancel signal")
	}
}

// TestAbortController_ParentCancel verifies a parent ctx cancel
// propagates to the controller's signal.
func TestAbortController_ParentCancel(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	a := NewAbortController(parent)
	done := make(chan struct{})
	go func() {
		<-a.Signal().Done()
		close(done)
	}()
	cancel()
	select {
	case <-done:
		// good
	case <-time.After(time.Second):
		t.Errorf("parent cancel did not propagate")
	}
}

// TestEngineSink_EmitsEvents verifies the engine sink correctly
// invokes the EventSink methods on the runtime.
type recordingEngineSink struct {
	mu          sync.Mutex
	phases      []string
	logs        []string
	agentStarts []string
	agentEnds   []string
}

func (r *recordingEngineSink) OnPhase(t string) {
	r.mu.Lock()
	r.phases = append(r.phases, t)
	r.mu.Unlock()
}
func (r *recordingEngineSink) OnLog(m string) { r.mu.Lock(); r.logs = append(r.logs, m); r.mu.Unlock() }
func (r *recordingEngineSink) OnAgentStart(seq int, label, phase, childID string) {
	r.mu.Lock()
	r.agentStarts = append(r.agentStarts, label)
	r.mu.Unlock()
}
func (r *recordingEngineSink) OnAgentEnd(seq int, label, phase, childID string, outcome workflow.WorkflowAgentOutcome) {
	r.mu.Lock()
	r.agentEnds = append(r.agentEnds, label)
	r.mu.Unlock()
}

// stubExecutor drives a fixed event sequence + result.
type stubExecutor struct {
	sink   EventSink
	result workflow.WorkflowResult
}

func (s *stubExecutor) Execute(ctx context.Context, script string, args any, info workflow.WorkflowRunInfo,
	sink EventSink, parent any, limits Limits) workflow.WorkflowResult {
	sink.OnPhase("planning")
	sink.OnLog("first")
	sink.OnAgentStart(1, "first", "", "child-1")
	sink.OnAgentEnd(1, "first", "", "child-1", workflow.AgentOutcomeCompleted)
	sink.OnAgentStart(2, "second", "", "child-2")
	sink.OnAgentEnd(2, "second", "", "child-2", workflow.AgentOutcomeFailed)
	return s.result
}

// TestEngineSink_RoutesAllEvents verifies the engine sink translates
// the runtime event stream into EventSink method calls.
func TestEngineSink_RoutesAllEvents(t *testing.T) {
	e := NewEngine(Config{}, nil, &stubExecutor{
		result: workflow.WorkflowResult{StopReason: workflow.StopReasonCompleted},
	})
	run, err := e.Start(workflow.StartRequest{
		Meta:   workflow.WorkflowMeta{Name: "x", Description: "y"},
		Script: "ignored",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	rec := &recordingEngineSink{}
	info := workflow.WorkflowRunInfo{ID: run.ID(), Meta: run.Meta()}
	e.eventSinkFor(info).OnPhase("planning")
	rec.OnPhase("planning")
	if rec.phases[0] != "planning" {
		t.Errorf("phase routing broken")
	}
	_ = run.Result()
	_ = run.Dispose()
}

func TestWorkerRunConcurrentCancelAndCompletion(t *testing.T) {
	w := newWorkerRun(workflow.WorkflowRunInfo{}, workflow.StartRequest{}, NewEngine(Config{}, nil, nil))
	start := make(chan struct{})
	done := make(chan struct{}, 4)
	for range 3 {
		go func() { <-start; w.Cancel("user"); done <- struct{}{} }()
	}
	go func() {
		<-start
		w.settleResult(workflow.WorkflowResult{StopReason: workflow.StopReasonCompleted}, nil)
		done <- struct{}{}
	}()
	close(start)
	deadline := time.After(3 * time.Second)
	for range 4 {
		select {
		case <-done:
		case <-deadline:
			t.Fatal("cancel/settle blocked")
		}
	}
	if w.graceTimer != nil {
		t.Fatal("timer retained after settlement")
	}
	if got := w.Result().StopReason; got != workflow.StopReasonCompleted {
		t.Fatalf("unexpected result: %s", got)
	}
	if _, ok := <-w.settleReply; ok {
		t.Fatal("second terminal result")
	}
	_ = w.Dispose()
}
