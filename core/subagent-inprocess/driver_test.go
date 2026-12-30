package subagentinprocess

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/subagent"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"

	agentloop "go-harness/core/agent-loop"
)

// ---- adapters ----

// textAdapter answers every call with plain text.
type textAdapter struct{}

func (a *textAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	return textTurn(yield, "这是子代理的答案。")
}

func textTurn(yield func(llm.StreamChunk) error, text string) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: text}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: text}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

func toolTurn(yield func(llm.StreamChunk) error, callID, name, args string) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkToolCallDelta, CallID: callID, CallName: name, ArgumentsDelta: args}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Block: &llm.ContentBlock{Type: llm.BlockToolCall, CallID: callID, CallName: name, Arguments: args}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishToolCalls})
}

// maxTokensAdapter finishes with max-tokens.
type maxTokensAdapter struct{}

func (a *maxTokensAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "截断"}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: "截断"}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishMaxTokens})
}

// failAdapter fails the first call with a provider error.
type failAdapter struct{}

func (a *failAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	return llm.NewLlmError(llm.CodeProvider, "scripted failure")
}

// blockAdapter blocks one call until released (cancel/dispose tests). It
// observes the request signal like a real transport, so a canceled turn
// actually ends.
type blockAdapter struct{ release chan struct{} }

func (a *blockAdapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	select {
	case <-ctx.Done():
		return llm.NewLlmError(llm.CodeProvider, "blocked call aborted")
	case <-a.release:
	}
	return textTurn(yield, "ok")
}

// structuredAdapter: call 1 = structured_output tool call, call 2 = final
// text.
type structuredAdapter struct{}

func (a *structuredAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if len(opts.Messages) <= 1 {
		return toolTurn(yield, "cap_1", llm.WireToolName(StructuredOutputTool), `{"summary":"结论","score":7}`)
	}
	return textTurn(yield, "完成")
}

// structuredThenBlockedAdapter: call 1 = structured_output, call 2 =
// another tool attempt (must be denied by the guard), call 3+ = text
// (the test asserts the model receives the denial and moves on — dsh
// parity default has no LegacyMaxSteps cap, so an adapter that keeps
// returning tool calls forever would loop indefinitely). See
// agent/turn-stopping parity work, 2026-09-10.
type structuredThenBlockedAdapter struct {
	calls int
}

func (a *structuredThenBlockedAdapter) Stream(_ context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	a.calls++
	switch a.calls {
	case 1:
		return toolTurn(yield, "cap_1", llm.WireToolName(StructuredOutputTool), `{"summary":"结论","score":7}`)
	case 2:
		return toolTurn(yield, "cap_2", llm.WireToolName("todo_write"), `{"todos":[{"content":"x","status":"pending"}]}`)
	default:
		return textTurn(yield, "结构化任务已完成，余额不再追加。")
	}
}

// ---- harness ----

type harness struct {
	ctx      *cordis.Context
	registry *agent.AgentRegistry
	subs     *subagent.Runtime
}

func bootSubagent(t *testing.T, adapter llm.Adapter) *harness {
	t.Helper()
	ctx := cordis.New()
	mount := func(p *cordis.Plugin) {
		t.Helper()
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin())
	mount(session.Plugin())
	mount(llm.Plugin())
	mount(tools.Plugin())
	mount(agent.Plugin())
	mount(agentloop.Plugin())
	mount(subagent.Plugin())

	llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if !ok {
		t.Fatal("llm service missing")
	}
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	subs, _ := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
	if _, err := subs.RegisterProvider(NewSpawnProvider(ctx, "spawn")); err != nil {
		t.Fatal(err)
	}
	if _, err := subs.RegisterProvider(NewForkProvider(ctx, "fork")); err != nil {
		t.Fatal(err)
	}
	return &harness{ctx: ctx, registry: registry, subs: subs}
}

func (h *harness) parent(t *testing.T, id string) agent.Agent {
	t.Helper()
	return h.parentWithCwd(t, id, "")
}

// parentWithCwd creates the parent at a non-empty cwd so a child subagent
// can inherit it (dsh childSessionMeta: meta.cwd = parentHeader.cwd). Empty
// cwd is allowed and reproduces the bare-parent path used by the other
// tests in this file.
func (h *harness) parentWithCwd(t *testing.T, id, cwd string) agent.Agent {
	t.Helper()
	a, err := h.registry.Create(h.ctx, agent.CreateAgentOptions{ID: id, Provider: "test", Model: "m", Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func startReq(parent agent.Agent, prompt string) *subagent.StartRequest {
	return &subagent.StartRequest{
		Parent: parent,
		Signal: context.Background(),
		Prompt: []llm.ContentBlock{llm.NewTextBlock(prompt)},
	}
}

// TestSpawnOneShotRun: the full foreground path — published child, one
// turn, completed result, descriptor + lineage in the durable log, and
// disposal releasing the registry entry.
func TestSpawnOneShotRun(t *testing.T) {
	h := bootSubagent(t, &textAdapter{})
	parent := h.parent(t, "parent_1")
	run, err := h.subs.Start("spawn", startReq(parent, "独立任务"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not settle")
	}
	result := run.Result()
	if result.StopReason != subagent.StopReasonCompleted {
		t.Fatalf("stopReason = %q, want completed", result.StopReason)
	}
	if len(result.Output) != 1 || result.Output[0].Text != "这是子代理的答案。" {
		t.Fatalf("output = %+v", result.Output)
	}
	child := run.LocalAgent
	if child == nil {
		t.Fatal("local run must expose the child agent")
	}
	header := child.Session().Header()
	if header.ParentSession != "parent_1" || header.Origin != "subagent" || header.DelegationDepth != 1 {
		t.Fatalf("child header lineage wrong: %+v", header)
	}
	// descriptor 折得出且为 one-shot。
	desc, ok, err := subagent.FoldDescriptor(child.Session().Events(), header.SeedLength)
	if err != nil || !ok || desc.Mode != subagent.DescriptorModeOneShot || desc.Provider != "spawn" {
		t.Fatalf("descriptor = %+v, %v, %v", desc, ok, err)
	}
	// The published child entered its parent's catalog (dsh start →
	// establishCatalogChild) — the browser's header child tree.
	def := subagent.CatalogProjectionDefinition()
	state := def.Init(parent.Session().Header())
	for _, ev := range parent.Session().Events() {
		state = def.Apply(state, ev)
	}
	if rows, _ := def.View(state).([]map[string]any); len(rows) != 1 || rows[0]["id"] != child.ID() || rows[0]["mode"] != subagent.DescriptorModeOneShot {
		t.Fatalf("parent catalog = %#v, want the one-shot child", rows)
	}
	if err := run.Dispose(); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.registry.Get(run.ID); ok {
		t.Fatal("child still registered after dispose")
	}
}

// barrierAdapter holds every call until n calls are in flight, so sibling
// children all reach their first step before any finishes.
type barrierAdapter struct {
	arrived chan struct{}
	n       int
}

func (a *barrierAdapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	a.arrived <- struct{}{}
	for len(a.arrived) < a.n {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return textTurn(yield, "done")
}

// TestConcurrentOneShotDescriptors: concurrent siblings (a workflow
// fan-out) each get exactly their own descriptor. Regression: the
// pre-step listener was not agent-scoped, so one child's descriptor landed
// in whichever sibling stepped first and the others had none — the server
// then refused to follow them ("subagent descriptor is unavailable").
func TestConcurrentOneShotDescriptors(t *testing.T) {
	const n = 4
	h := bootSubagent(t, &barrierAdapter{arrived: make(chan struct{}, n), n: n})
	parent := h.parent(t, "parent_1")
	runs := make([]*subagent.Run, n)
	for i := range runs {
		req := startReq(parent, "task")
		req.Label = fmt.Sprintf("child-%d", i)
		run, err := h.subs.Start("spawn", req)
		if err != nil {
			t.Fatal(err)
		}
		runs[i] = run
	}
	for i, run := range runs {
		select {
		case <-run.Done:
		case <-time.After(5 * time.Second):
			t.Fatalf("run %d did not settle", i)
		}
		sess := run.LocalAgent.Session()
		count := 0
		for _, ev := range sess.Events() {
			if ev.Type == "subagent/descriptor" {
				count++
			}
		}
		desc, ok, err := subagent.FoldDescriptor(sess.Events(), sess.Header().SeedLength)
		if count != 1 || err != nil || !ok || desc.Label != fmt.Sprintf("child-%d", i) {
			t.Fatalf("child %d: %d descriptors, folded %+v ok=%v err=%v", i, count, desc, ok, err)
		}
		_ = run.Dispose()
	}
}

// TestForkSeedPrefix: a fork child's seed is the parent's completed-turn
// prefix; the child sees the parent's messages through the surface.
func TestForkSeedPrefix(t *testing.T) {
	h := bootSubagent(t, &textAdapter{})
	parent := h.parent(t, "parent_1")
	if err := parent.Send(llm.NewUserMessage("父回合")); err != nil {
		t.Fatal(err)
	}
	<-parent.WhenIdle()

	run, err := h.subs.Start("fork", startReq(parent, "基于对话的续作"))
	if err != nil {
		t.Fatal(err)
	}
	<-run.Done
	result := run.Result()
	if result.StopReason != subagent.StopReasonCompleted {
		t.Fatalf("stopReason = %q", result.StopReason)
	}
	child := run.LocalAgent
	header := child.Session().Header()
	if header.SeedLength == 0 {
		t.Fatal("fork child must record the inherited prefix length")
	}
	prefixLen := len(CompletedTurnPrefix(parent.Session()))
	if header.SeedLength != prefixLen {
		t.Fatalf("seedLength = %d, want %d", header.SeedLength, prefixLen)
	}
	// 子 surface 包含父的已完成消息 + 子自己的提示 + 回答。
	surface := child.Session().Surface()
	if len(surface) < 3 {
		t.Fatalf("fork surface = %d messages, want >= 3 (parent turn + child prompt + answer)", len(surface))
	}
	_ = run.Dispose()
}

// TestCancelledRunAborts: disposal after publication settles the run with
// stopReason aborted and releases the child.
func TestCancelledRunAborts(t *testing.T) {
	adapter := &blockAdapter{release: make(chan struct{})}
	h := bootSubagent(t, adapter)
	parent := h.parent(t, "parent_1")
	run, err := h.subs.Start("spawn", startReq(parent, "长任务"))
	if err != nil {
		t.Fatal(err)
	}
	// 等回合真正跑起来再处置。
	deadline := time.Now().Add(3 * time.Second)
	for parent.Status() == "idle" && time.Now().Before(deadline) {
	}
	if run.LocalAgent.Status() != "running" {
		t.Fatal("child never started its turn")
	}
	if err := run.Dispose(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.Done:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled run did not settle")
	}
	if got := run.Result().StopReason; got != subagent.StopReasonAborted {
		t.Fatalf("stopReason = %q, want aborted", got)
	}
	close(adapter.release)
}

// TestPrePublicationAbort: a signal canceled before start rejects without
// publishing anything.
func TestPrePublicationAbort(t *testing.T) {
	h := bootSubagent(t, &textAdapter{})
	parent := h.parent(t, "parent_1")
	signal, cancel := context.WithCancel(context.Background())
	cancel()
	req := startReq(parent, "x")
	req.Signal = signal
	if _, err := h.subs.Start("spawn", req); err == nil {
		t.Fatal("aborted signal must reject the start")
	}
}

// TestStructuredOutput: the capture tool commits the validated value; the
// result carries it with stopReason completed.
func TestStructuredOutput(t *testing.T) {
	h := bootSubagent(t, &structuredAdapter{})
	parent := h.parent(t, "parent_1")
	req := startReq(parent, "结构化任务")
	req.OutputSchema = losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{"summary":{"type":"string"},"score":{"type":"integer"}},
		"required":["summary","score"],
		"additionalProperties":false}`))
	run, err := h.subs.Start("spawn", req)
	if err != nil {
		t.Fatal(err)
	}
	<-run.Done
	result := run.Result()
	if result.StopReason != subagent.StopReasonCompleted {
		t.Fatalf("stopReason = %q, want completed", result.StopReason)
	}
	if result.Structured == nil {
		t.Fatal("structured value missing")
	}
	rec, ok := result.Structured.(map[string]any)
	if !ok || rec["summary"] != "结论" {
		t.Fatalf("structured = %+v", result.Structured)
	}
	_ = run.Dispose()
}

// TestStructuredGuardDeniesLaterCalls: after capture, further tool calls
// are denied — the model's second attempt fails and the captured value
// still wins.
func TestStructuredGuardDeniesLaterCalls(t *testing.T) {
	h := bootSubagent(t, &structuredThenBlockedAdapter{})
	parent := h.parent(t, "parent_1")
	req := startReq(parent, "结构化任务")
	req.OutputSchema = losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{"summary":{"type":"string"},"score":{"type":"integer"}},
		"required":["summary","score"],
		"additionalProperties":false}`))
	run, err := h.subs.Start("spawn", req)
	if err != nil {
		t.Fatal(err)
	}
	<-run.Done
	result := run.Result()
	if result.Structured == nil {
		t.Fatal("structured value must be captured despite the denied follow-up")
	}
	// 被拒的 todo.add 调用以 isError 落日志。
	sawDenied := false
	for _, ev := range run.LocalAgent.Session().Events() {
		if ev.Type != "tool/result" {
			continue
		}
		var d struct {
			Name    string      `json:"name"`
			Message llm.Message `json:"message"`
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil || json.Unmarshal(raw, &d) != nil {
			continue
		}
		if d.Name == "todo_write" && d.Message.IsError { // V4: isError is message-level
			sawDenied = true
		}
	}
	if !sawDenied {
		t.Fatal("the post-capture tool call was not denied")
	}
	_ = run.Dispose()
}

// TestInheritsParentCwd: an in-process subagent must inherit the parent
// session's working directory into the child's session header (dsh
// in-process-driver spec "preserves its cwd": parent created at /workspace,
// child header.cwd must equal /workspace). Without this, the child's tools
// fall back to the shell runtime cwd / plugin root instead of the parent's
// workspace — the wire-level symptom of "subagent doesn't see parent dir".
func TestInheritsParentCwd(t *testing.T) {
	h := bootSubagent(t, &textAdapter{})
	parent := h.parentWithCwd(t, "parent_cwd", "/workspace")
	run, err := h.subs.Start("spawn", startReq(parent, "继承工作目录"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not settle")
	}
	if run.Result().StopReason != subagent.StopReasonCompleted {
		t.Fatalf("stopReason = %q, want completed", run.Result().StopReason)
	}
	child := run.LocalAgent
	if child == nil {
		t.Fatal("local run must expose the child agent")
	}
	if got := child.Session().Header().Cwd; got != "/workspace" {
		t.Fatalf("child header.cwd = %q, want %q (parent's workspace)", got, "/workspace")
	}
	_ = run.Dispose()
}

// TestInheritsParentCwdFork: same invariant for the fork provider (the
// child's seed carries the parent's prefix but the cwd still must come from
// the parent's header, not the seed prefix).
func TestInheritsParentCwdFork(t *testing.T) {
	h := bootSubagent(t, &textAdapter{})
	parent := h.parentWithCwd(t, "parent_cwd_fork", "/workspace")
	if err := parent.Send(llm.NewUserMessage("父回合")); err != nil {
		t.Fatal(err)
	}
	<-parent.WhenIdle()

	run, err := h.subs.Start("fork", startReq(parent, "续作"))
	if err != nil {
		t.Fatal(err)
	}
	<-run.Done
	if got := run.LocalAgent.Session().Header().Cwd; got != "/workspace" {
		t.Fatalf("fork child header.cwd = %q, want %q", got, "/workspace")
	}
	_ = run.Dispose()
}

// TestStopReasonMappings: max-tokens and error ends map to the seam
// vocabulary.
func TestStopReasonMappings(t *testing.T) {
	cases := []struct {
		name    string
		adapter llm.Adapter
		want    string
	}{
		{"max-tokens", &maxTokensAdapter{}, subagent.StopReasonMaxTokens},
		{"error", &failAdapter{}, subagent.StopReasonError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := bootSubagent(t, tc.adapter)
			parent := h.parent(t, "parent_1")
			run, err := h.subs.Start("spawn", startReq(parent, "任务"))
			if err != nil {
				t.Fatal(err)
			}
			<-run.Done
			if got := run.Result().StopReason; got != tc.want {
				t.Fatalf("stopReason = %q, want %q", got, tc.want)
			}
			_ = run.Dispose()
		})
	}
}
