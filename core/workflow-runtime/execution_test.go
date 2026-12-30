package workflowruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-harness/core/workflow"
	"go-harness/util/losslessjson"
)

// ── fakes ──────────────────────────────────────────────────────────────

type agentEvent struct {
	kind                  string // start | end
	seq                   int
	label, phase, childID string
	outcome               workflow.WorkflowAgentOutcome
}

// recordingSink captures every observation; goroutine-safe because agent
// events arrive from child goroutines.
type recordingSink struct {
	mu     sync.Mutex
	phases []string
	logs   []string
	agents []agentEvent
}

func (s *recordingSink) OnPhase(title string) {
	s.mu.Lock()
	s.phases = append(s.phases, title)
	s.mu.Unlock()
}
func (s *recordingSink) OnLog(msg string) { s.mu.Lock(); s.logs = append(s.logs, msg); s.mu.Unlock() }
func (s *recordingSink) OnAgentStart(seq int, label, phase, childID string) {
	s.mu.Lock()
	s.agents = append(s.agents, agentEvent{kind: "start", seq: seq, label: label, phase: phase, childID: childID})
	s.mu.Unlock()
}
func (s *recordingSink) OnAgentEnd(seq int, label, phase, childID string, outcome workflow.WorkflowAgentOutcome) {
	s.mu.Lock()
	s.agents = append(s.agents, agentEvent{kind: "end", seq: seq, label: label, phase: phase, childID: childID, outcome: outcome})
	s.mu.Unlock()
}

func (s *recordingSink) events(kind string) []agentEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []agentEvent
	for _, e := range s.agents {
		if e.kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// fakePort runs each child through run(req, ctx); it tracks concurrency
// and disposals.
type fakePort struct {
	run      func(ctx context.Context, req AgentStartRequest) (ChildResult, error)
	startErr error

	mu       sync.Mutex
	reqs     []AgentStartRequest
	live     int
	peak     int
	disposed atomic.Int32
	seq      atomic.Int32
}

func (p *fakePort) StartAgent(ctx context.Context, req AgentStartRequest) (ChildHandle, error) {
	if p.startErr != nil {
		return nil, p.startErr
	}
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.live++
	p.peak = max(p.peak, p.live)
	p.mu.Unlock()
	return &fakeHandle{port: p, req: req, id: fmt.Sprintf("child-%d", p.seq.Add(1))}, nil
}

type fakeHandle struct {
	port *fakePort
	req  AgentStartRequest
	id   string
	once sync.Once
}

func (h *fakeHandle) ID() string { return h.id }
func (h *fakeHandle) Await(ctx context.Context) (ChildResult, error) {
	if h.port.run == nil {
		return ChildResult{StopReason: "completed", Text: "ok:" + h.req.Prompt}, nil
	}
	return h.port.run(ctx, h.req)
}
func (h *fakeHandle) Dispose() {
	h.once.Do(func() {
		h.port.disposed.Add(1)
		h.port.mu.Lock()
		h.port.live--
		h.port.mu.Unlock()
	})
}

func run(t *testing.T, ctx context.Context, limits Limits, port *fakePort, body string, args any) (Outcome, *recordingSink) {
	t.Helper()
	sink := &recordingSink{}
	if limits.MaxConcurrentAgents == 0 {
		limits.MaxConcurrentAgents = 16
	}
	type res struct{ o Outcome }
	ch := make(chan res, 1)
	go func() { ch <- res{NewExecution(ctx, limits, sink, port).Run(body, args)} }()
	select {
	case r := <-ch:
		return r.o, sink
	case <-time.After(10 * time.Second):
		t.Fatal("execution did not settle within 10s")
		return Outcome{}, nil
	}
}

func wantCode(t *testing.T, err error, code workflow.WorkflowErrorCode) {
	t.Helper()
	var we *workflow.WorkflowError
	if !errors.As(err, &we) {
		t.Fatalf("err = %v (%T), want WorkflowError %s", err, err, code)
	}
	if we.Code != code {
		t.Fatalf("code = %s (%v), want %s", we.Code, err, code)
	}
}

func structured(js string) losslessjson.Value { return losslessjson.MustUnmarshal([]byte(js)) }

// ── script basics ──────────────────────────────────────────────────────

func TestRun_PlainAndAwaitedReturn(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `const x = await Promise.resolve(41); return {n: x + 1, args}`, map[string]any{"k": "v"})
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	m := o.Value.(map[string]any)
	if m["n"] != int64(42) || m["args"].(map[string]any)["k"] != "v" {
		t.Fatalf("value = %#v", o.Value)
	}
}

func TestRun_UndefinedReturnIsNil(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `phase("p")`, nil)
	if o.Err != nil || o.Value != nil {
		t.Fatalf("outcome = %#v", o)
	}
}

func TestRun_ParseErrorsAreScriptParse(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `return (`, nil)
	wantCode(t, o.Err, workflow.ErrCodeScriptParse)
	o, _ = run(t, context.Background(), Limits{}, &fakePort{}, "export const meta = {name: 'x'}\nreturn 1", nil)
	wantCode(t, o.Err, workflow.ErrCodeScriptParse)
}

// Regression: a script that throws must fail the run. The old runtime
// reported a rejected script promise as a completed run with no value.
func TestRun_ScriptThrowFailsRun(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `await null; throw new Error("boom")`, nil)
	if o.Err == nil || !strings.Contains(o.Err.Error(), "boom") {
		t.Fatalf("err = %v, want boom", o.Err)
	}
}

func TestRun_UnserializableResult(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `return () => 1`, nil)
	wantCode(t, o.Err, workflow.ErrCodeResultUnserializable)
}

func TestRun_SyncTimeout(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{SyncTimeout: 100 * time.Millisecond}, &fakePort{}, `while (true) {}`, nil)
	if o.Err == nil || !strings.Contains(o.Err.Error(), "synchronous timeout") {
		t.Fatalf("err = %v", o.Err)
	}
}

func TestRun_StalledPromiseFailsInsteadOfHanging(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `await new Promise(() => {}); return 1`, nil)
	if o.Err == nil || !strings.Contains(o.Err.Error(), "never settle") {
		t.Fatalf("err = %v", o.Err)
	}
}

// RALPH_SCRIPT's round-failed shape: null-valued keys survive and numbers
// materialize as int64 (tool-ralph validation depends on both).
func TestRun_MaterializePreservesNullKeys(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `
		let previous;
		return { status: 'round-failed', roundsStarted: 1, lastReport: previous ?? null };`, nil)
	m := o.Value.(map[string]any)
	if v, has := m["lastReport"]; !has || v != nil {
		t.Fatalf("lastReport = %#v (present=%v)", v, has)
	}
	if m["roundsStarted"] != int64(1) {
		t.Fatalf("roundsStarted = %#v", m["roundsStarted"])
	}
}

func TestPhaseAndLogHooks(t *testing.T) {
	o, sink := run(t, context.Background(), Limits{}, &fakePort{}, `phase("plan"); log("a"); phase("build"); log("b")`, nil)
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	if strings.Join(sink.phases, ",") != "plan,build" || strings.Join(sink.logs, ",") != "a,b" {
		t.Fatalf("phases=%v logs=%v", sink.phases, sink.logs)
	}
	o, _ = run(t, context.Background(), Limits{}, &fakePort{}, `phase("")`, nil)
	wantCode(t, o.Err, workflow.ErrCodeInvalidArgument)
}

// ── agent() ────────────────────────────────────────────────────────────

func TestAgent_TextResultAndLifecycle(t *testing.T) {
	port := &fakePort{}
	o, sink := run(t, context.Background(), Limits{}, port, `phase("count"); return await agent("hello\nworld")`, nil)
	if o.Err != nil || o.Value != "ok:hello\nworld" || o.AgentsStarted != 1 {
		t.Fatalf("outcome = %#v", o)
	}
	starts, ends := sink.events("start"), sink.events("end")
	if len(starts) != 1 || len(ends) != 1 {
		t.Fatalf("agent events = %+v", sink.agents)
	}
	want := agentEvent{kind: "start", seq: 1, label: "hello", phase: "count", childID: "child-1"}
	if starts[0] != want {
		t.Fatalf("start = %+v, want %+v", starts[0], want)
	}
	if ends[0].outcome != workflow.AgentOutcomeCompleted {
		t.Fatalf("end = %+v", ends[0])
	}
	if port.disposed.Load() != 1 {
		t.Fatalf("disposed %d children, want 1", port.disposed.Load())
	}
}

// Regression for the `{}` results: a structured child value (lossless
// JSON, json.Number numbers) reaches the script as plain data.
func TestAgent_StructuredValueIsPlainData(t *testing.T) {
	port := &fakePort{run: func(_ context.Context, req AgentStartRequest) (ChildResult, error) {
		return ChildResult{StopReason: "completed", Structured: structured(`{"path":"a.md","words":153,"ratio":0.5,"tags":["x"]}`)}, nil
	}}
	o, _ := run(t, context.Background(), Limits{}, port, `
		const r = await agent("count", { schema: { type: "object", properties: { words: { type: "number" } } } });
		return { r, doubled: r.words * 2, keys: Object.keys(r).length };`, nil)
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	m := o.Value.(map[string]any)
	if m["doubled"] != int64(306) || m["keys"] != int64(4) {
		t.Fatalf("value = %#v", o.Value)
	}
	r := m["r"].(map[string]any)
	if r["path"] != "a.md" || r["ratio"] != 0.5 {
		t.Fatalf("r = %#v", r)
	}
}

func TestAgent_FailedChildResolvesNull(t *testing.T) {
	port := &fakePort{run: func(_ context.Context, req AgentStartRequest) (ChildResult, error) {
		if req.Prompt == "err" {
			return ChildResult{StopReason: "error"}, nil
		}
		return ChildResult{StopReason: "completed"}, nil // schema requested but nothing captured
	}}
	o, sink := run(t, context.Background(), Limits{}, port, `
		return [await agent("err"), await agent("noschema", { schema: { type: "object" } })]`, nil)
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	if arr := o.Value.([]any); arr[0] != nil || arr[1] != nil {
		t.Fatalf("value = %#v", o.Value)
	}
	for _, e := range sink.events("end") {
		if e.outcome != workflow.AgentOutcomeFailed {
			t.Fatalf("end = %+v, want failed", e)
		}
	}
}

func TestAgent_ValidationRejectsAndIsCatchable(t *testing.T) {
	cases := map[string]workflow.WorkflowErrorCode{
		`agent("")`:                                  workflow.ErrCodeInvalidArgument,
		`agent("x", { effort: "high" })`:             workflow.ErrCodeUnsupportedOption,
		`agent("x", { bogus: 1 })`:                   workflow.ErrCodeUnsupportedOption,
		`agent("x", { label: 7 })`:                   workflow.ErrCodeInvalidArgument,
		`agent("x", 5)`:                              workflow.ErrCodeInvalidArgument,
		`agent("x", { schema: { type: "string" } })`: workflow.ErrCodeUnsupportedSchema,
	}
	for call, code := range cases {
		t.Run(call, func(t *testing.T) {
			o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `return await `+call, nil)
			wantCode(t, o.Err, code)
			// agent() is async: the failure is a rejection a script can catch.
			o, _ = run(t, context.Background(), Limits{}, &fakePort{}, `try { await `+call+` } catch (e) { return [e.name, e.code] }`, nil)
			if arr, _ := o.Value.([]any); len(arr) != 2 || arr[0] != "WorkflowError" || arr[1] != string(code) {
				t.Fatalf("caught = %#v err=%v", o.Value, o.Err)
			}
		})
	}
}

func TestAgent_StartFailureIsFatal(t *testing.T) {
	port := &fakePort{startErr: errors.New("provider missing")}
	o, sink := run(t, context.Background(), Limits{}, port, `return await parallel([() => agent("a")])`, nil)
	wantCode(t, o.Err, workflow.ErrCodeAgentStart)
	if len(sink.agents) != 0 {
		t.Fatalf("no lifecycle for an unstarted child: %+v", sink.agents)
	}
}

func TestAgent_AwaitFaultIsFatalAgentResult(t *testing.T) {
	port := &fakePort{run: func(context.Context, AgentStartRequest) (ChildResult, error) {
		return ChildResult{}, errors.New("transport broke")
	}}
	o, sink := run(t, context.Background(), Limits{}, port, `return await parallel([() => agent("a")])`, nil)
	wantCode(t, o.Err, workflow.ErrCodeAgentResult)
	if ends := sink.events("end"); len(ends) != 1 || ends[0].outcome != workflow.AgentOutcomeFailed {
		t.Fatalf("lifecycle not paired: %+v", sink.agents)
	}
	if port.disposed.Load() != 1 {
		t.Fatal("child not disposed")
	}
}

func TestAgent_TotalCap(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{MaxTotalAgents: 2}, &fakePort{}, `
		await agent("a"); await agent("b"); await agent("c")`, nil)
	wantCode(t, o.Err, workflow.ErrCodeAgentCap)
	if o.AgentsStarted != 2 {
		t.Fatalf("AgentsStarted = %d", o.AgentsStarted)
	}
}

func TestDefaultLabel(t *testing.T) {
	if got := defaultLabel("short\nsecond"); got != "short" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("字", 60)
	if got := defaultLabel(long); got != strings.Repeat("字", 47)+"…" {
		t.Fatalf("got %q", got)
	}
}

// ── combinators + concurrency ──────────────────────────────────────────

// Regression for the user-visible bug: the exact script shape the model
// wrote — pipeline() with an async stage awaiting agent(). Each item must
// carry the child's value (the old runtime returned unawaited Promises,
// serialized as {}).
func TestPipeline_AsyncStageAwaitsAgent(t *testing.T) {
	port := &fakePort{run: func(_ context.Context, req AgentStartRequest) (ChildResult, error) {
		return ChildResult{StopReason: "completed", Structured: structured(`{"path":"` + req.Prompt + `","words":` + fmt.Sprint(len(req.Prompt)) + `}`)}, nil
	}}
	o, _ := run(t, context.Background(), Limits{}, port, `
		const schema = { type: "object", properties: { path: { type: "string" }, words: { type: "number" } } };
		const rows = await pipeline(args.files, async (_prev, file) => await agent(file, { schema, label: file }));
		const ok = rows.filter(Boolean);
		return { counted: ok.length, total: ok.reduce((a, r) => a + r.words, 0), perFile: ok };`,
		map[string]any{"files": []any{"a.md", "bb.md", "ccc.md", "dddd.md"}})
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	m := o.Value.(map[string]any)
	if m["counted"] != int64(4) || m["total"] != int64(4+5+6+7) {
		t.Fatalf("value = %#v", o.Value)
	}
	if first := m["perFile"].([]any)[0].(map[string]any); first["path"] != "a.md" {
		t.Fatalf("perFile[0] = %#v", first)
	}
}

func TestPipeline_StageChainAndPerItemNull(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `
		return await pipeline([1, 2, 3],
			(prev, item) => item * 2,
			async (prev, item, idx) => { if (idx === 1) throw new Error("x"); return prev + 10 })`, nil)
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	arr := o.Value.([]any)
	if arr[0] != int64(12) || arr[1] != nil || arr[2] != int64(16) {
		t.Fatalf("value = %#v", arr)
	}
}

func TestParallel_OrdinaryThrowNullsFatalPropagates(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `
		return await parallel([() => "ok", () => { throw new Error("boom") }, async () => 42])`, nil)
	if arr := o.Value.([]any); o.Err != nil || arr[0] != "ok" || arr[1] != nil || arr[2] != int64(42) {
		t.Fatalf("outcome = %#v", o)
	}
	o, _ = run(t, context.Background(), Limits{}, &fakePort{}, `return await parallel([() => agent("")])`, nil)
	wantCode(t, o.Err, workflow.ErrCodeInvalidArgument)
}

// Fatality is host identity: a script-built look-alike dissolves to null.
func TestParallel_FatalityCannotBeForged(t *testing.T) {
	o, _ := run(t, context.Background(), Limits{}, &fakePort{}, `
		return await parallel([() => { const e = new Error("fake"); e.name = "WorkflowError"; e.code = "AGENT_CAP"; e.fatal = true; throw e }])`, nil)
	if arr := o.Value.([]any); o.Err != nil || len(arr) != 1 || arr[0] != nil {
		t.Fatalf("outcome = %#v", o)
	}
}

func TestCombinators_ArgumentValidationAndItemCap(t *testing.T) {
	for body, code := range map[string]workflow.WorkflowErrorCode{
		`await parallel("x")`:                         workflow.ErrCodeInvalidArgument,
		`await parallel([1])`:                         workflow.ErrCodeInvalidArgument,
		`await pipeline("x", a => a)`:                 workflow.ErrCodeInvalidArgument,
		`await pipeline([1])`:                         workflow.ErrCodeInvalidArgument,
		`await pipeline([1], 2)`:                      workflow.ErrCodeInvalidArgument,
		`await parallel([() => 1, () => 2, () => 3])`: workflow.ErrCodeItemCap,
		`await pipeline([1, 2, 3], a => a)`:           workflow.ErrCodeItemCap,
	} {
		o, _ := run(t, context.Background(), Limits{MaxItemsPerCall: 2}, &fakePort{}, body, nil)
		wantCode(t, o.Err, code)
	}
}

// Children run concurrently: each blocks until all four have started, so
// a sequential runtime would deadlock (and the test time out).
func TestConcurrency_ChildrenRunInParallel(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(4)
	port := &fakePort{run: func(ctx context.Context, req AgentStartRequest) (ChildResult, error) {
		wg.Done()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			return ChildResult{}, ctx.Err()
		}
		return ChildResult{StopReason: "completed", Text: req.Prompt}, nil
	}}
	o, _ := run(t, context.Background(), Limits{MaxConcurrentAgents: 4}, port, `
		return await parallel(["a", "b", "c", "d"].map(p => () => agent(p)))`, nil)
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	if strings.Join(toStrings(o.Value.([]any)), "") != "abcd" || port.peak != 4 {
		t.Fatalf("value = %#v peak = %d", o.Value, port.peak)
	}
}

// The slot semaphore bounds concurrency to MaxConcurrentAgents.
func TestConcurrency_SlotsBoundLiveChildren(t *testing.T) {
	port := &fakePort{run: func(_ context.Context, req AgentStartRequest) (ChildResult, error) {
		time.Sleep(30 * time.Millisecond)
		return ChildResult{StopReason: "completed", Text: req.Prompt}, nil
	}}
	o, _ := run(t, context.Background(), Limits{MaxConcurrentAgents: 2}, port, `
		return await pipeline(["1", "2", "3", "4", "5", "6"], async (_p, x) => await agent(x))`, nil)
	if o.Err != nil {
		t.Fatal(o.Err)
	}
	if port.peak != 2 || o.AgentsStarted != 6 || port.disposed.Load() != 6 {
		t.Fatalf("peak=%d started=%d disposed=%d", port.peak, o.AgentsStarted, port.disposed.Load())
	}
}

// Canceling the run context settles with ErrCodeCancelled promptly, cancels the
// in-flight children and still disposes them.
func TestCancel_StopsRunAndChildren(t *testing.T) {
	started := make(chan struct{}, 2)
	var sawCancel atomic.Int32
	port := &fakePort{run: func(ctx context.Context, _ AgentStartRequest) (ChildResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		sawCancel.Add(1)
		return ChildResult{}, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; <-started; cancel() }()
	o, _ := run(t, ctx, Limits{}, port, `return await parallel([() => agent("a"), () => agent("b")])`, nil)
	wantCode(t, o.Err, workflow.ErrCodeCancelled)
	deadline := time.Now().Add(2 * time.Second)
	for (sawCancel.Load() < 2 || port.disposed.Load() < 2) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sawCancel.Load() != 2 || port.disposed.Load() != 2 {
		t.Fatalf("children canceled=%d disposed=%d", sawCancel.Load(), port.disposed.Load())
	}
}

func toStrings(xs []any) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i], _ = x.(string)
	}
	return out
}
