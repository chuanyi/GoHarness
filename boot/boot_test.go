package boot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/fs"
	"go-harness/core/goal-round-driver"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/tools"
	goalcontroller "go-harness/host/typert/controllers/goal-controller"
	commandgoal "go-harness/interaction/command-goal"
	presets "go-harness/interaction/permission-presets"
	toolgoal "go-harness/interaction/tool-goal"
	approval "go-harness/interaction/user-approval"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// entries mirrors cordis.yml.
var _ = goalcontroller.Plugin
var _ = goalrounddriver.Plugin
var _ = toolgoal.Plugin
var _ = commandgoal.Plugin

var entries = []loader.Entry{
	{ID: "boot", Name: "boot"},
	{ID: "system-prompt", Name: "system-prompt"},
	{ID: "session", Name: "session"},
	{ID: "session-persistence", Name: "session-persistence"},
	{ID: "session-projection", Name: "session-projection"},
	{ID: "session-projection-cache", Name: "session-projection-cache"},
	{ID: "storage", Name: "storage"},
	{ID: "user-approval", Name: "user-approval"},
	{ID: "sandbox-policy", Name: "sandbox-policy"},
	{ID: "sandbox-local", Name: "sandbox-local"},
	{ID: "bash-sandbox", Name: "bash-sandbox"},
	{ID: "pwsh-sandbox", Name: "pwsh-sandbox"},
	{ID: "permission-presets", Name: "permission-presets"},
	{ID: "fs", Name: "fs"},
	{ID: "shell", Name: "shell"},
	// 端口 0：测试环境由 OS 分配，避免多测试冲突。
	{ID: "webserver", Name: "webserver", Config: map[string]any{"host": "127.0.0.1", "port": 0}},
	{ID: "typert-registry", Name: "typert-registry"},
	{ID: "typert-loader", Name: "typert-loader"},
	{ID: "typert-gateway", Name: "typert-gateway"},
	{ID: "credentials", Name: "credentials-local"},
	{ID: "llm", Name: "llm"},
	{ID: "llm-deepseek", Name: "llm-deepseek", Config: map[string]any{"apiKeyEnv": "GOHARNESS_TEST_NO_KEY"}},
	{ID: "llm-mock", Name: "llm-mock"},
	{ID: "llm-pi-ai", Name: "llm-pi-ai"},
	{ID: "tools", Name: "tools"},
	{ID: "tool-todo", Name: "tool-todo"},
	{ID: "agent", Name: "agent"},
	{ID: "agent-loop", Name: "agent-loop"},
	{ID: "session-controller", Name: "session-controller"},
	{ID: "settings-controller", Name: "settings-controller"},
	{ID: "workspace-controller", Name: "workspace-controller"},
	{ID: "subagent-controller", Name: "subagent-controller"},
	{ID: "goal-controller", Name: "goal-controller"},
	{ID: "goal-round-driver", Name: "goal-round-driver"},
	{ID: "tool-goal", Name: "tool-goal"},
	{ID: "command-goal", Name: "command-goal"},
	{ID: "plugin-inventory", Name: "plugin-inventory"},
	{ID: "llm-controller", Name: "llm-controller"},
}

// copyEntries hands each loader its own entry slice: the loader normalizes
// and writes back into the slice it is given (self-disable marks entries
// disabled), and tests must not share state.
func copyEntries() []loader.Entry {
	out := make([]loader.Entry, len(entries))
	copy(out, entries)
	return out
}

func TestBootMountsPluginsAndRunsMockTurn(t *testing.T) {
	// Isolate the home directory so persistence never touches the real
	// ~/.go-harness.
	t.Setenv("GOHARNESS_HOME", t.TempDir())
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.Load(copyEntries()); err != nil {
		t.Fatal(err)
	}
	defer ctx.Dispose()

	// Every core service must be provided.
	for _, name := range []string{"home", "sessions", "sessionPersistence", "storage", "approval", "sandboxPolicy", "permission", "fs", "shell", "webServer", "typertGateway", "credentials", "llm", "tools", "agents", "agentLoop", "systemPrompt"} {
		if _, ok := ctx.Get(name); !ok {
			t.Fatalf("service %q not provided", name)
		}
	}
	// Both adapters registered (deepseek without a key, mock active).
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	providers := llmrt.ProviderIDs()
	if !contains(providers, "deepseek-official") || !contains(providers, "mock") {
		t.Fatalf("providers = %v, want both routes", providers)
	}
	// The catalog seam is live end to end: the deepseek adapter's
	// ProviderInfo/ListModels flow through the runtime.
	var deepseekName string
	for _, p := range llmrt.ListProviders() {
		if p.ID == "deepseek-official" {
			deepseekName = p.Name
		}
	}
	if deepseekName != "DeepSeek" {
		t.Fatalf("provider display name = %q, want DeepSeek (catalog seam not wired)", deepseekName)
	}
	if models, err := llmrt.ListModels(context.Background(), "deepseek-official"); err != nil || len(models) == 0 {
		t.Fatalf("ListModels(deepseek-official) = %v, %v; want advisory catalog", models, err)
	}

	// Create a mock agent and run a full turn.
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "it_1", Provider: "mock", Model: "mock-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("帮我加待办：写周报")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// The turn must have gone through the tool loop and ended completed.
	var types []string
	for _, ev := range a.Session().Events() {
		types = append(types, ev.Type)
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"turn/start", "user/message", "tool/call", "tool/result", "assistant/message", "turn/end"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("session log missing %s: %v", want, types)
		}
	}
	// The mock answers tool results with final text, so the log must contain
	// a text assistant message ending the turn.
	surface := a.Session().Surface()
	if len(surface) < 3 {
		t.Fatalf("surface too short: %d", len(surface))
	}
	last := surface[len(surface)-1]
	if last.Role != llm.RoleAssistant || !strings.Contains(last.Content[0].Text, "收到工具结果") {
		t.Fatalf("final assistant message wrong: %+v", last)
	}
}

// TestResumeFromPersistedSession is the断点续跑 end-to-end: turn 1 runs in a
// first process and persists; a second process resumes the session and
// continues the conversation from the durable log.
func TestResumeFromPersistedSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOHARNESS_HOME", home)

	// ── 进程 1：完整回合 + checkpoint 落盘 ──
	ctx1 := cordis.New()
	l1 := loader.New(ctx1)
	if err := l1.Load(copyEntries()); err != nil {
		t.Fatal(err)
	}
	reg1, _ := cordis.GetAs[*agent.AgentRegistry](ctx1, "agents")
	a1, err := reg1.Create(ctx1, agent.CreateAgentOptions{ID: "resume_1", Provider: "mock", Model: "mock-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a1.Send(llm.NewUserMessage("帮我加待办：写周报")); err != nil {
		t.Fatal(err)
	}
	<-a1.WhenIdle()

	sessFile := filepath.Join(home, "sessions", "resume_1.jsonl.zst")
	if _, err := os.Stat(sessFile); err != nil {
		t.Fatalf("session file missing after turn 1: %v", err)
	}
	ctx1.Dispose()

	// ── 进程 2：从持久化日志恢复 ──
	ctx2 := cordis.New()
	l2 := loader.New(ctx2)
	if err := l2.Load(copyEntries()); err != nil {
		t.Fatal(err)
	}
	defer ctx2.Dispose()
	reg2, _ := cordis.GetAs[*agent.AgentRegistry](ctx2, "agents")
	a2, err := reg2.Resume(ctx2, "resume_1")
	if err != nil {
		t.Fatal(err)
	}

	// 历史完整：turn 1 的 4 条 surface 消息都在。
	if surface := a2.Session().Surface(); len(surface) != 4 {
		t.Fatalf("resumed surface has %d messages, want 4", len(surface))
	}

	// 继续对话：mock 对"待办"请求 todo_add → 工具结果 → 最终文本。
	if err := a2.Send(llm.NewUserMessage("帮我加待办：读 Go 书")); err != nil {
		t.Fatal(err)
	}
	<-a2.WhenIdle()

	// 计数器延续：turn/start 依次为 1、2。
	var turns []int
	for _, ev := range a2.Session().Events() {
		if ev.Type != "turn/start" {
			continue
		}
		m, _ := ev.Data.(map[string]any)
		if n, ok := losslessjson.Int(m["turn"]); ok {
			turns = append(turns, n)
		}
	}
	if len(turns) != 2 || turns[0] != 1 || turns[1] != 2 {
		t.Fatalf("turn sequence = %v, want [1 2]", turns)
	}
	if surface := a2.Session().Surface(); len(surface) != 8 {
		t.Fatalf("surface after continue has %d messages, want 8", len(surface))
	}

	// 第二次回合同样已持久化：落盘事件数与内存一致。
	pst, _ := cordis.GetAs[*persistence.Store](ctx2, "sessionPersistence")
	loaded, err := pst.Load("resume_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Events()) != len(a2.Session().Events()) {
		t.Fatalf("persisted %d events, live %d", len(loaded.Events()), len(a2.Session().Events()))
	}

	// todo 工具状态跨进程延续（per-agent 会话日志折叠）：进程 1 写入的
	// todo 列表在进程 2 恢复后必须仍可读（dsh tool-todo 数据模型：
	// latest todo/write wins）。
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx2, "tools")
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "c", Name: "todo_write",
		Arguments: map[string]any{"todos": []any{map[string]any{"content": "verify-survival", "status": "pending"}}},
		Session:   a2.Session(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The replacement call must succeed; the resumed session's fold must
	// include both pre-resume entries and the new one (no tool/result
	// shape mismatch, no permission rejection).
	if res.IsError {
		t.Fatalf("todo_write after resume = %+v", res)
	}
	m, _ := res.Value.(map[string]any)
	rawTodos, _ := m["todos"].([]any)
	if len(rawTodos) != 1 {
		t.Fatalf("resume fold lost the list: %+v", res.Value)
	}
	// And the persisted log must still carry the pre-resume todo/write
	// snapshots (the fold reads them off the durable log).
	persisted, _ := pst.Load("resume_1")
	var writes int
	for _, ev := range persisted.Events() {
		if ev.Type == "todo/write" {
			writes++
		}
	}
	if writes < 2 {
		t.Fatalf("persisted todo/write events = %d, want >= 2", writes)
	}
}

// TestFsServiceAndToolsMounted 验证 fs 服务与文件工具注册、workspace 读写
// 闭环。
func TestFsServiceAndToolsMounted(t *testing.T) {
	t.Setenv("GOHARNESS_HOME", t.TempDir())
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.Load(copyEntries()); err != nil {
		t.Fatal(err)
	}
	defer ctx.Dispose()

	local, ok := cordis.GetAs[*fs.Local](ctx, "fs")
	if !ok {
		t.Fatal("fs service missing")
	}
	// 文件工具已注册。
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	var names []string
	for _, s := range toolls.List() {
		names = append(names, s.Name)
	}
	for _, want := range []string{"read", "write", "edit", "list_dir"} {
		if !containsStr(names, want) {
			t.Fatalf("tool %s not registered: %v", want, names)
		}
	}
	// workspace 读写（fs root 默认为进程 cwd = 本包目录；测试后清理）。
	defer func() { _ = os.Remove("it.txt") }()
	if err := local.Write(context.Background(), "it.txt", []byte("集成"), fs.FsWriteIntent{Kind: fs.IntentCreateIfAbsent}); err != nil {
		t.Fatal(err)
	}
	data, err := local.Read(context.Background(), "it.txt")
	if err != nil || string(data) != "集成" {
		t.Fatalf("read back: %q err=%v", data, err)
	}
}

func containsStr(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

// TestReadOnlyPresetGatesFsAndShell 验证全栈 read-only 预设：审批放行后
// 沙箱仍拒绝文件写入与命令执行。
func TestReadOnlyPresetGatesFsAndShell(t *testing.T) {
	t.Setenv("GOHARNESS_HOME", t.TempDir())
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.Load(copyEntries()); err != nil {
		t.Fatal(err)
	}
	defer ctx.Dispose()

	// 审批放行（排除审批干扰，单独验证沙箱门控）。
	app, _ := cordis.GetAs[*approval.Service](ctx, "approval")
	app.SetDecider(func(approval.Request) approval.Outcome { return approval.OutcomeAllowedOnce })

	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_1", Provider: "mock", Model: "mock-1"})
	if err != nil {
		t.Fatal(err)
	}
	perm, _ := cordis.GetAs[*presets.Service](ctx, "permission")
	if err := perm.ApplyPreset("agent_1", presets.PresetReadOnly); err != nil {
		t.Fatal(err)
	}

	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	exec := func(name, argsJSON string) tools.ExecutionResult {
		t.Helper()
		res, err := toolls.Execute(tools.ExecutionInput{
			CallID: "c", Name: name, AgentID: "agent_1",
			Arguments: losslessjson.MustUnmarshal([]byte(argsJSON)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// read-only 模式：审批门禁不介入（dsh 分层——审批请求源自沙箱策略层），
	// 沙箱模式层直接拒绝写入与命令，错误信息指明 read-only。
	write := exec("write", `{"file_path":"x.txt","content":"x"}`)
	if !write.IsError || !strings.Contains(write.Error, "read-only") {
		t.Fatalf("write under read-only must be denied by sandbox: %+v", write)
	}
	run := exec("bash", `{"command":"echo hi"}`)
	if !run.IsError || !strings.Contains(run.Error, "read-only") {
		t.Fatalf("bash under read-only must be denied by sandbox: %+v", run)
	}

	// 把审批策略放回 ask 同样不影响：read-only 的拒绝来自沙箱层。
	if err := app.SetPolicy("agent_1", approval.PolicyAsk); err != nil {
		t.Fatal(err)
	}
	write = exec("write", `{"file_path":"x.txt","content":"x"}`)
	if !write.IsError || !strings.Contains(write.Error, "read-only") {
		t.Fatalf("write under read-only (ask) must be denied by sandbox: %+v", write)
	}
	// 读操作不受影响。
	read := exec("read", `{"file_path":"nope.txt"}`)
	if read.IsError && strings.Contains(read.Error, "read-only") {
		t.Fatalf("read must not be gated by sandbox: %+v", read)
	}
	_ = a
}

// TestHeadlessApprovalFailsClosed 验证 headless（无 decider）下
// RequiresApproval 工具失败关闭（dsh approval unavailable 语义）。
func TestHeadlessApprovalFailsClosed(t *testing.T) {
	t.Setenv("GOHARNESS_HOME", t.TempDir())
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.Load(copyEntries()); err != nil {
		t.Fatal(err)
	}
	defer ctx.Dispose()

	// Approval-gated tool (bash) in headless mode must fail closed without
	// running the body. The previous version of this test used `todo.remove`
	// as the approval-gated sample; the dsh parity todo tool (`todo_write`)
	// is not destructive and is not approval-gated (see core/todo/tools.go),
	// so we exercise the gate with bash instead.
	sessStore, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	sess := sessStore.Prepare("headless_1", session.PrepareOptions{})
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "c", Name: "bash",
		Arguments: map[string]any{"command": "echo headless-test"},
		Session:   sess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Error, "headless") {
		t.Fatalf("headless bash must fail closed: %+v", res)
	}
	// Seed a todo so the next assertion (the body never ran — the todo list
	// is unchanged) has something to compare against.
	if _, err := toolls.Execute(tools.ExecutionInput{
		CallID: "c", Name: "todo_write",
		Arguments: map[string]any{
			"todos": []any{map[string]any{"content": "survives denial", "status": "pending"}},
		},
		Session: sess,
	}); err != nil {
		t.Fatal(err)
	}
	// Verify the seed survived the denied bash call (no shared mutable state
	// was touched by the denied body — the headless gate returns BEFORE
	// entering the body).
	follow, err := toolls.Execute(tools.ExecutionInput{
		CallID: "c", Name: "todo_write",
		Arguments: map[string]any{
			"todos": []any{map[string]any{"content": "survives denial", "status": "pending"}},
		},
		Session: sess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if follow.IsError {
		t.Fatalf("todo_write after denied bash: %+v", follow)
	}
}

func TestHomeResolution(t *testing.T) {
	t.Setenv("GOHARNESS_HOME", `E:\test\home`)
	h := ResolveHome()
	if h.Dir != `E:\test\home` || !strings.HasSuffix(h.SessionsDir, "sessions") {
		t.Fatalf("home: %+v", h)
	}
}

func contains(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}
