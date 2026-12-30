package toolsubagent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/jobs"
	jobslocal "go-harness/core/jobs-local"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/subagent"
	subagentmodelselection "go-harness/core/subagent-model-selection"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"

	agentloop "go-harness/core/agent-loop"
	subagentinprocess "go-harness/core/subagent-inprocess"
)

// textAdapter answers every call with plain text.
type textAdapter struct{}

func (a *textAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "子代理完成了任务。"}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: "子代理完成了任务。"}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

// delegateAdapter: the parent session delegates a foreground task; every
// other session (the child) answers with plain text. The adapter is shared
// by parent and child, so routing keys on the session id.
type delegateAdapter struct{}

func (a *delegateAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	// 父只委托第一次（消息数 >1 时收尾）；子会话直接回答。
	if opts.SessionID == "parent_1" && len(opts.Messages) <= 1 {
		return toolCall(yield, "d1", llm.WireToolName("subagent"), `{"description":"算个结果","prompt":"独立计算","run_in_background":false}`)
	}
	return textTurn(yield, "子代理完成了任务。")
}

func toolCall(yield func(llm.StreamChunk) error, callID, name, args string) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkToolCallDelta, CallID: callID, CallName: name, ArgumentsDelta: args}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Block: &llm.ContentBlock{Type: llm.BlockToolCall, CallID: callID, CallName: name, Arguments: args}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishToolCalls})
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

type home struct{ dir string }

func (h home) SessionsDirPath() string { return h.dir }

// bootTool mounts the full stack plus one tool-subagent instance.
func bootTool(t *testing.T, adapter llm.Adapter, config map[string]any) (*cordis.Context, *agent.AgentRegistry, *tools.ToolRuntime, *subagent.Runtime) {
	t.Helper()
	ctx := cordis.New()
	homeDir := t.TempDir()
	if _, err := ctx.Provide("home", home{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin, cfg any) {
		t.Helper()
		if _, err := ctx.Plugin(p, cfg); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin(), nil)
	mount(session.Plugin(), nil)
	mount(persistence.Plugin(), nil)
	mount(llm.Plugin(), nil)
	mount(tools.Plugin(), nil)
	mount(agent.Plugin(), nil)
	mount(agentloop.Plugin(), nil)
	mount(subagent.Plugin(), nil)
	// spawn/fork 后端（providerPlugin 构造）。
	mount(subagentinprocess.PluginSpawn(), nil)
	mount(subagentinprocess.PluginFork(), nil)
	mount(Plugin(), config)
	// Mount jobs-local so tool-subagent's run_in_background:true path
	// has a registry to consume. Without a controller attached the
	// verbatim fallback still surfaces; the relevant test calls
	// AttachController before re-issuing the tool call.
	mount(jobslocal.Plugin(), nil)

	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	subs, _ := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
	// 收尾顺序：排干续传森林 → 等 agent 全闲 → 等在途持久化写清零 →
	// 处置 fiber。Windows 上 TempDir 清理不允许残留文件句柄。
	t.Cleanup(func() {
		_ = subs.Drain()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			busy := false
			for _, a := range registry.List() {
				if a.Status() == "running" {
					busy = true
				}
			}
			if !busy {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if pst, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence"); ok {
			pst.WaitIdle()
		}
		_ = ctx.Dispose()
		// Windows 防毒/索引可能短暂持有新写文件的句柄：自行重试清空
		// 目录，框架随后的 TempDir RemoveAll 就不会撞上残留句柄。
		for range 50 {
			if os.RemoveAll(homeDir) == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return ctx, registry, toolls, subs
}

// TestForegroundDelegation: the model delegates a foreground task; the
// child answers, the parent's turn continues with the rendered result.
func TestForegroundDelegation(t *testing.T) {
	ctx, registry, toolls, _ := bootTool(t, &delegateAdapter{}, map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
	})
	_ = ctx
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("帮我算")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// 子会话产生且描述符为 one-shot spawn。
	var childID string
	for _, ev := range a.Session().Events() {
		if ev.Type != "tool/result" {
			continue
		}
		raw, _ := losslessjson.Marshal(ev.Data)
		var d struct {
			Name  string         `json:"name"`
			Value map[string]any `json:"value"`
		}
		if json.Unmarshal(raw, &d) == nil && d.Name == "subagent" {
			childID, _ = d.Value["runId"].(string)
		}
	}
	if childID == "" {
		t.Fatal("subagent tool result missing the run id")
	}
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	childSess, ok := store.Get(childID)
	if !ok {
		t.Fatal("child session not in the store")
	}
	desc, ok, err := subagent.FoldDescriptor(childSess.Events(), childSess.Header().SeedLength)
	if err != nil || !ok || desc.Mode != subagent.DescriptorModeOneShot || desc.Provider != "spawn" {
		t.Fatalf("descriptor = %+v, %v, %v", desc, ok, err)
	}
	// 父回合里能看到渲染的子答案（tool/result message 是 tool-result
	// 包装块，文本在包装块的内层 content 里）。
	found := false
	for _, ev := range a.Session().Events() {
		if ev.Type != "tool/result" {
			continue
		}
		raw, _ := losslessjson.Marshal(ev.Data)
		var d struct {
			Message llm.Message `json:"message"`
		}
		if json.Unmarshal(raw, &d) == nil && deepText(d.Message) == "子代理完成了任务。" {
			found = true
		}
	}
	if !found {
		t.Fatal("parent turn did not see the child's rendered answer")
	}
	_ = toolls
}

// TestContinuableBackgroundDelegation: the continuable instance defaults
// to background; the tool returns the durable subagent id and the parent
// later receives the settlement notice.
func TestContinuableBackgroundDelegation(t *testing.T) {
	adapter := &bgAdapter{}
	ctx, registry, _, _ := bootTool(t, adapter, map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "continuable",
	})
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("后台任务")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// 工具返回 {kind: continuable, subagentId}。
	var subagentID string
	for _, ev := range a.Session().Events() {
		if ev.Type != "tool/result" {
			continue
		}
		raw, _ := losslessjson.Marshal(ev.Data)
		var d struct {
			Name  string         `json:"name"`
			Value map[string]any `json:"value"`
		}
		if json.Unmarshal(raw, &d) == nil && d.Name == "subagent" {
			subagentID, _ = d.Value["subagentId"].(string)
		}
	}
	if subagentID == "" {
		t.Fatal("continuable delegation did not return the subagent id")
	}
	// 子结算后父收到结算交代（父闲 → 新回合）。
	waitFor(t, func() bool {
		for _, ev := range a.Session().Events() {
			if ev.Type != "user/message" {
				continue
			}
			raw, _ := losslessjson.Marshal(ev.Data)
			var m llm.Message
			if json.Unmarshal(raw, &m) == nil && m.Source.Kind == llm.SourceSubagentSettled {
				return true
			}
		}
		return false
	})
}

// bgAdapter: the parent delegates (continuable background defaults true)
// on its FIRST stream call, then acknowledges the subagent settlement
// on subsequent calls (a real LLM would respond to the settlement;
// this mock used to return the same tool call forever, which made the
// test depend on the legacy LegacyMaxSteps hard cap to converge — see
// agent/turn-stopping parity work, 2026-09-10). Every other session
// answers with plain text.
type bgAdapter struct {
	calls map[string]int
}

func (a *bgAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if a.calls == nil {
		a.calls = map[string]int{}
	}
	a.calls[opts.SessionID]++
	if opts.SessionID == "parent_1" && a.calls[opts.SessionID] == 1 {
		return toolCall(yield, "d1", llm.WireToolName("subagent"), `{"description":"后台算","prompt":"慢慢算"}`)
	}
	return textTurn(yield, "后台子代理完成。")
}

// TestToolSchemaWording: fork 与 spawn 实例的工具 schema 文案按
// inheritsParentContext 分支（逐字 pin 抽查）。
func TestToolSchemaWording(t *testing.T) {
	ctx, registry, toolls, _ := bootTool(t, &textAdapter{}, map[string]any{
		"provider": "fork", "toolName": "subagent_fork", "backgroundMode": "one-shot",
	})
	_ = registry
	// spawn 实例由 bootTool 未挂载（只挂了 fork 实例）——再挂一个 spawn 实例。
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
	}); err != nil {
		t.Fatal(err)
	}
	forkDef, ok := toolls.Get("subagent_fork")
	if !ok {
		t.Fatal("fork tool missing")
	}
	if !contains(forkDef.Description, "inherits this conversation") {
		t.Fatalf("fork wording missing: %s", forkDef.Description)
	}
	spawnDef, ok := toolls.Get("subagent")
	if !ok {
		t.Fatal("spawn tool missing")
	}
	if !contains(spawnDef.Description, "it does not see this conversation") {
		t.Fatalf("spawn wording missing: %s", spawnDef.Description)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func textOf(m llm.Message) string {
	for _, b := range m.Content {
		if b.Type == llm.BlockText {
			return b.Text
		}
	}
	return ""
}

// deepText collects the message's own text plus any tool-result wrapper's
// inner text.
func deepText(m llm.Message) string {
	out := textOf(m)
	if out != "" {
		return out
	}
	for _, b := range m.Content {
		if b.Type != llm.BlockToolResult {
			continue
		}
		for _, inner := range b.Content {
			if inner.Type == llm.BlockText {
				return inner.Text
			}
		}
	}
	return ""
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached within 5s")
}

// TestOneShotBackgroundDelegationReturnsJobId: the run_in_background:true
// path through tool-subagent hands the work to the jobs registry
// instead of returning the verbatim dsh fallback. Without a controller
// attached the fallback surfaces; with a controller the result is
// {kind: 'background', jobId: 'subagent-N'}.
func TestOneShotBackgroundDelegationReturnsJobId(t *testing.T) {
	ctx, registry, toolls, _ := bootTool(t, &textAdapter{}, map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
	})
	_ = ctx
	// Pre-create a parent agent so rc.AgentID resolves.
	if _, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "agent_1", Provider: "test", Model: "m"}); err != nil {
		t.Fatal(err)
	}

	// Without a controller, the verbatim error still surfaces.
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID:    "b1",
		Name:      "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"description":"独立计算","prompt":"算个结果","run_in_background":true}`)),
		AgentID:   "agent_1",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected IsError=true without a controller attached")
	}
	if !strings.Contains(res.Error, "background jobs unavailable") {
		t.Fatalf("verbatim fallback missing; got %q", res.Error)
	}

	// Attach a controller and retry — now the result must be a job id.
	if reg, ok := cordis.GetAs[*jobslocal.LocalJobRegistry](ctx, jobs.ServiceName); ok {
		reg.AttachController("tool-subagent-test")
	}

	res, err = toolls.Execute(tools.ExecutionInput{
		CallID:    "b2",
		Name:      "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"description":"独立计算","prompt":"算个结果","run_in_background":true}`)),
		AgentID:   "agent_1",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatalf("execute after attach: %v", err)
	}
	if res.IsError {
		t.Fatalf("execute after attach returned error: %+v", res)
	}
	val, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("value is not a map: %T", res.Value)
	}
	if got := val["kind"]; got != "background" {
		t.Fatalf("kind = %v, want background", got)
	}
	if got, _ := val["jobId"].(jobs.JobID); string(got) != "subagent-1" {
		t.Fatalf("jobId = %v (%T), want subagent-1", val["jobId"], val["jobId"])
	}
	// Render text matches the wire contract (Phase 1 ships the
	// dsh verbatim "task" wording; tool-jobs (Phase 2) will re-render
	// via job_output once it lands).
	if len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "started background subagent task subagent-1") {
		t.Fatalf("render missing expected text; got %+v", res.Content)
	}
}

// selectionAdapter honors every (provider, model) combination as long
// as the adapter is registered for that provider id. Used by the
// model-selection tests below.
type selectionAdapter struct{}

func (a *selectionAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	return textTurn(yield, "selection ok")
}

// bootWithSelection mounts the same stack as bootTool plus a
// subagent-model-selection-settings plugin with the supplied policy.
func bootWithSelection(t *testing.T, enabled bool, routes []subagentmodelselection.AllowedModelRoute) (
	*cordis.Context, *agent.AgentRegistry, *tools.ToolRuntime,
) {
	t.Helper()
	ctx := cordis.New()
	homeDir := t.TempDir()
	if _, err := ctx.Provide("home", home{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin, cfg any) {
		t.Helper()
		if _, err := ctx.Plugin(p, cfg); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin(), nil)
	mount(session.Plugin(), nil)
	mount(persistence.Plugin(), nil)
	mount(sessionproj.Plugin(), nil)
	mount(llm.Plugin(), nil)
	mount(tools.Plugin(), nil)
	mount(agent.Plugin(), nil)
	mount(agentloop.Plugin(), nil)
	mount(subagent.Plugin(), nil)
	mount(subagentinprocess.PluginSpawn(), nil)
	mount(subagentinprocess.PluginFork(), nil)
	mount(subagentmodelselection.Plugin(), map[string]any{
		"enabled":       enabled,
		"allowedModels": routesAsAny(routes),
	})
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test", "alt"}, &selectionAdapter{}); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	t.Cleanup(func() {
		_ = ctx.Dispose()
		for range 50 {
			if os.RemoveAll(homeDir) == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return ctx, registry, toolls
}

func routesAsAny(routes []subagentmodelselection.AllowedModelRoute) []any {
	out := make([]any, 0, len(routes))
	for _, r := range routes {
		out = append(out, map[string]any{"provider": r.Provider, "model": r.Model})
	}
	return out
}

// TestModelSelectionDisabledRejectsRouteFields: when the tool is NOT
// opted in (modelSelectionSettings:false), any model-facing
// provider/model/reasoning_effort field is rejected at the JSON
// boundary (dsh "hides and rejects route fields when selection is
// disabled").
func TestModelSelectionDisabledRejectsRouteFields(t *testing.T) {
	ctx := cordis.New()
	homeDir := t.TempDir()
	if _, err := ctx.Provide("home", home{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin, cfg any) {
		t.Helper()
		if _, err := ctx.Plugin(p, cfg); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin(), nil)
	mount(session.Plugin(), nil)
	mount(persistence.Plugin(), nil)
	mount(llm.Plugin(), nil)
	mount(tools.Plugin(), nil)
	mount(agent.Plugin(), nil)
	mount(agentloop.Plugin(), nil)
	mount(subagent.Plugin(), nil)
	mount(subagentinprocess.PluginSpawn(), nil)
	mount(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		// modelSelectionSettings deliberately false
	})
	t.Cleanup(func() {
		_ = ctx.Dispose()
		_ = os.RemoveAll(homeDir)
	})
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test"}, &selectionAdapter{}); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID:    "r1",
		Name:      "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"description":"d","prompt":"p","provider":"alt","model":"x"}`)),
		AgentID:   a.ID(),
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected rejection when selection is disabled; got value=%v", res.Value)
	}
	if !strings.Contains(res.Error, "modelSelectionSettings is not enabled") {
		t.Fatalf("rejection message mismatch: %q", res.Error)
	}
}

// TestModelSelectionEnabledAcceptsAllowedRoute: when the tool IS opted
// in and the policy permits the route, the delegation succeeds and
// the chosen provider/model propagates into the child session's log
// (dsh "selects an unlisted complete route").
func TestModelSelectionEnabledAcceptsAllowedRoute(t *testing.T) {
	routes := []subagentmodelselection.AllowedModelRoute{
		{Provider: "alt", Model: "x"},
	}
	ctx, registry, toolls := bootWithSelection(t, true, routes)
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		"modelSelectionSettings": true,
	}); err != nil {
		t.Fatal(err)
	}
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "r1",
		Name:   "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(
			`{"description":"d","prompt":"p","provider":"alt","model":"x"}`,
		)),
		AgentID: a.ID(),
		Signal:  context.Background(),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.IsError {
		t.Fatalf("execute returned error: %+v", res)
	}
	// Verify the Session captured the policy projection event.
	captured := false
	for _, ev := range a.Session().Events() {
		if ev.Type == subagentmodelselection.SessionEventType {
			captured = true
			break
		}
	}
	if !captured {
		t.Fatal("expected subagent/model-selection-policy event on parent session")
	}
}

// TestModelSelectionEnabledRejectsUnlistedRoute: enabled policy with a
// single allowed route; the model picks a different route and the
// delegation is rejected (dsh "rejects enabled model selection when
// the provider cannot apply Agent options" / assertAllowedModelSelection).
func TestModelSelectionEnabledRejectsUnlistedRoute(t *testing.T) {
	routes := []subagentmodelselection.AllowedModelRoute{
		{Provider: "alt", Model: "x"},
	}
	ctx, registry, toolls := bootWithSelection(t, true, routes)
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		"modelSelectionSettings": true,
	}); err != nil {
		t.Fatal(err)
	}
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "r1",
		Name:   "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(
			`{"description":"d","prompt":"p","provider":"alt","model":"forbidden"}`,
		)),
		AgentID: a.ID(),
		Signal:  context.Background(),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected rejection of unlisted route; got value=%v", res.Value)
	}
	if !strings.Contains(res.Error, "is not allowed") {
		t.Fatalf("rejection message mismatch: %q", res.Error)
	}
}

// TestModelSelectionEnabledRequiresPartialRoute: provider without
// model is rejected at the merge helper (dsh "child LLM `provider`
// and `model` must be supplied together").
func TestModelSelectionEnabledRequiresPartialRoute(t *testing.T) {
	routes := []subagentmodelselection.AllowedModelRoute{
		{Provider: "alt", Model: "x"},
	}
	ctx, registry, toolls := bootWithSelection(t, true, routes)
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		"modelSelectionSettings": true,
	}); err != nil {
		t.Fatal(err)
	}
	a, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "r1",
		Name:   "subagent",
		Arguments: losslessjson.MustUnmarshal([]byte(
			`{"description":"d","prompt":"p","provider":"alt"}`,
		)),
		AgentID: a.ID(),
		Signal:  context.Background(),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected rejection of partial route; got value=%v", res.Value)
	}
	if !strings.Contains(res.Error, "must be supplied together") {
		t.Fatalf("rejection message mismatch: %q", res.Error)
	}
}

// TestModelSelectionToolRequiresService: modelSelectionSettings:true
// without the subagent-model-selection-settings plugin mounted is a
// fail-loud configuration error at plugin apply time. The error fires
// asynchronously and surfaces through the fiber's logger — capture it
// via LoggerExporter and assert on the captured record.
func TestModelSelectionToolRequiresService(t *testing.T) {
	ctx := cordis.New()
	homeDir := t.TempDir()
	if _, err := ctx.Provide("home", home{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	sink := &captureHandler{}
	if _, err := ctx.LoggerExporter(sink); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin, cfg any) {
		t.Helper()
		if _, err := ctx.Plugin(p, cfg); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin(), nil)
	mount(session.Plugin(), nil)
	mount(persistence.Plugin(), nil)
	mount(llm.Plugin(), nil)
	mount(tools.Plugin(), nil)
	mount(agent.Plugin(), nil)
	mount(agentloop.Plugin(), nil)
	mount(subagent.Plugin(), nil)
	mount(subagentinprocess.PluginSpawn(), nil)
	t.Cleanup(func() {
		_ = ctx.Dispose()
		_ = os.RemoveAll(homeDir)
	})
	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"provider": "spawn", "toolName": "subagent", "backgroundMode": "one-shot",
		"modelSelectionSettings": true,
	}); err != nil {
		t.Fatalf("Plugin mount returned err synchronously: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(sink.String(), "requires the `subagent-model-selection-settings` plugin") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected fail-loud log; got: %s", sink.String())
}

// captureHandler is a minimal slog.Handler that appends records to a
// shared buffer for later assertion. Tests use it to assert on log
// lines without printing noise to stdout.
type captureHandler struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprintf(&h.buf, "%s %s", r.Level.String(), r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&h.buf, " %s=%v", a.Key, a.Value.Any())
		return true
	})
	h.buf.WriteByte('\n')
	return nil
}
func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *captureHandler) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}
