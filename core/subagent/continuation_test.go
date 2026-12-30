package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"

	agentloop "go-harness/core/agent-loop"
)

// ---- adapters (shared with the driver tests' shape) ----

type contTextAdapter struct{}

func (a *contTextAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "答案" + num(len(opts.Messages))}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: "答案" + num(len(opts.Messages))}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

func num(n int) string {
	if n == 0 {
		return "0"
	}
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// blockContAdapter blocks the FIRST call only (child busy tests).
type blockContAdapter struct {
	release chan struct{}
}

// Stream holds every call until release closes. Blocking only the first
// call raced when two children ran concurrently: whichever called second
// finished at once (TestDrainDescendants saw the unrelated child vanish).
func (a *blockContAdapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	select {
	case <-ctx.Done():
		return llm.NewLlmError(llm.CodeProvider, "aborted")
	case <-a.release:
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "ok"}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: "ok"}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

// ---- harness ----

type contHarness struct {
	ctx      *cordis.Context
	registry *agent.AgentRegistry
	subs     *Runtime
	store    *session.Store
	pst      *persistence.Store
}

type testHome struct{ dir string }

func (h testHome) SessionsDirPath() string { return h.dir }

func bootContinuable(t *testing.T, adapter llm.Adapter) *contHarness {
	t.Helper()
	ctx := cordis.New()
	homeDir := t.TempDir()
	// 测试收尾顺序：排干续传森林 → 等所有 agent 回合结束（不再有新
	// checkpoint 开始）→ 等在途持久化写清零 → 处置 fiber（flusher 退出
	// 由 persistence 的 EffectAsync 处置器等待）。Windows 上 TempDir
	// 清理不允许残留文件句柄。
	t.Cleanup(func() {
		if subs, ok := cordis.GetAs[*Runtime](ctx, "subagents"); ok {
			_ = subs.Drain()
		}
		if reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents"); ok {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				busy := false
				for _, a := range reg.List() {
					if a.Status() == "running" {
						busy = true
					}
				}
				if !busy {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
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
	if _, err := ctx.Provide("home", testHome{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	mount := func(p *cordis.Plugin) {
		t.Helper()
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin())
	mount(session.Plugin())
	mount(persistence.Plugin())
	mount(llm.Plugin())
	mount(tools.Plugin())
	mount(agent.Plugin())
	mount(agentloop.Plugin())
	mount(Plugin())

	llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if !ok {
		t.Fatal("llm service missing")
	}
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	subs, _ := cordis.GetAs[*Runtime](ctx, "subagents")
	// 本地 fake provider：避免测试导入 subagent-inprocess（后者依赖本
	// 包，测试里会成环）。续传路径只消费 PrepareContinuable。
	if _, err := subs.RegisterProvider(&fakeContinuableProvider{name: "spawn"}); err != nil {
		t.Fatal(err)
	}
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	pst, _ := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
	return &contHarness{ctx: ctx, registry: registry, subs: subs, store: store, pst: pst}
}

func (h *contHarness) parent(t *testing.T, id string) agent.Agent {
	t.Helper()
	return h.parentWithCwd(t, id, "")
}

// parentWithCwd creates the parent with an explicit Cwd so the continuable
// child path can verify Cwd inheritance (dsh childSessionMeta). Mirrors the
// same helper in core/subagent-inprocess/driver_test.go.
func (h *contHarness) parentWithCwd(t *testing.T, id, cwd string) agent.Agent {
	t.Helper()
	a, err := h.registry.Create(h.ctx, agent.CreateAgentOptions{ID: id, Provider: "test", Model: "m", Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (h *contHarness) startChild(t *testing.T, parent agent.Agent, label string) ContinuableStart {
	t.Helper()
	started, err := h.subs.StartContinuable(&ContinuableStartSpec{
		Provider: "spawn",
		Label:    label,
		Request: &StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("任务")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return started
}

// messagesOf extracts user messages with a given source kind from a
// session log.
func messagesOf(s *session.Session, kind string) []llm.Message {
	var out []llm.Message
	for _, ev := range s.Events() {
		if ev.Type != "user/message" {
			continue
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil {
			continue
		}
		var m llm.Message
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.Source.Kind == kind {
			out = append(out, m)
		}
	}
	return out
}

// TestStartContinuableAndSettlementNotice: the child runs its initial
// turn, settles, and the parent receives the runtime's settlement account.
func TestStartContinuableAndSettlementNotice(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	parent := h.parent(t, "parent_1")
	started := h.startChild(t, parent, "查资料")
	if started.ChildID == "" || started.MessageID == "" {
		t.Fatalf("start = %+v", started)
	}

	// 子会话存在且被持久化（创建即 checkpoint：session/created 触发
	// flush）。
	waitForCond(t, func() bool {
		_, err := h.pst.ReadHeader(started.ChildID)
		return err == nil
	})

	// 等子结算 + 通知送达父（父闲 → Send 起一个回合；等父回合也结束）。
	waitForCond(t, func() bool {
		return len(messagesOf(parent.Session(), llm.SourceSubagentSettled)) > 0
	})
	<-parent.WhenIdle()

	// 子已处置：注册表无该子。
	if _, ok := h.registry.Get(started.ChildID); ok {
		t.Fatal("child still registered after settlement")
	}
	notice := messagesOf(parent.Session(), llm.SourceSubagentSettled)[0]
	if notice.Source.Form != llm.SourceFormNotice || notice.Source.SenderSessionID != started.ChildID {
		t.Fatalf("notice source = %+v", notice.Source)
	}
	if len(notice.Content) == 0 || textOfBlock(notice.Content[0]) != "Background subagent "+started.ChildID+" finished and will do no further work unless you send it more." {
		t.Fatalf("notice content = %+v", notice.Content)
	}
}

// TestStartContinuableEstablishesParentCatalog: an accepted continuable
// child enters its parent's catalog (dsh establishCatalogChild) — the only
// source the 0.1.7 browser has for the header child tree and child
// navigation. Before the port Go never wrote subagent/catalog, so no child
// was reachable from the UI.
func TestStartContinuableEstablishesParentCatalog(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	parent := h.parent(t, "parent_catalog")
	started := h.startChild(t, parent, "查资料")
	def := CatalogProjectionDefinition()
	state := def.Init(parent.Session().Header())
	for _, ev := range parent.Session().Events() {
		state = def.Apply(state, ev)
	}
	rows, _ := def.View(state).([]map[string]any)
	if len(rows) != 1 || rows[0]["id"] != started.ChildID || rows[0]["mode"] != DescriptorModeContinuable {
		t.Fatalf("parent catalog = %#v, want the continuable child %s", rows, started.ChildID)
	}
	waitForCond(t, func() bool {
		return len(messagesOf(parent.Session(), llm.SourceSubagentSettled)) > 0
	})
	<-parent.WhenIdle()
}

// TestContinuableInheritsParentCwd: a continuable child must record the
// parent's workspace in the persisted header (dsh continuation.ts:165 calls
// the same childSessionMeta helper as the one-shot path). The header is
// the single source of truth for the child's tools and for cold-resume
// rehydration — an empty Cwd here means the followup turn also has no
// workspace. ReadHeader covers the persisted side directly; the in-memory
// session is gone after settlement.
func TestContinuableInheritsParentCwd(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	parent := h.parentWithCwd(t, "parent_cwd", "/workspace")
	started := h.startChild(t, parent, "继承cwd")
	waitForCond(t, func() bool {
		_, err := h.pst.ReadHeader(started.ChildID)
		return err == nil
	})
	header, err := h.pst.ReadHeader(started.ChildID)
	if err != nil {
		t.Fatal(err)
	}
	if got := header.Cwd; got != "/workspace" {
		t.Fatalf("continuable child persisted header.cwd = %q, want %q", got, "/workspace")
	}
}

// TestFollowupColdResume: after the child settles, a follow-up
// cold-resumes the persisted conversation into a new Activation.
func TestFollowupColdResume(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	parent := h.parent(t, "parent_1")
	started := h.startChild(t, parent, "续传任务")
	waitForCond(t, func() bool {
		_, ok := h.registry.Get(started.ChildID)
		return !ok
	})

	// 冷续：持久化日志 + descriptor 重建。
	messageID, err := h.subs.Followup(parent, started.ChildID, []llm.ContentBlock{llm.NewTextBlock("再来一轮")}, SubagentFollowupOptions{
		Source: llm.Source{Kind: llm.SourceCoordinator, Form: llm.SourceFormRelay, SenderSessionID: parent.ID()},
		Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if messageID == "" {
		t.Fatal("followup returned no message id")
	}
	// 新 Activation 跑起来后注册表里有它。
	waitForCond(t, func() bool {
		a, ok := h.registry.Get(started.ChildID)
		return ok && a.Status() == "running"
	})
	// 等它再结算。
	waitForCond(t, func() bool {
		_, ok := h.registry.Get(started.ChildID)
		return !ok
	})
}

// TestInterruptAuthorization: wrong durable parent, self-targeting, and
// non-descendant ancestors are rejected; a valid interrupt cancels the
// busy child's turn without destroying its queue.
func TestInterruptAuthorization(t *testing.T) {
	adapter := &blockContAdapter{release: make(chan struct{})}
	h := bootContinuable(t, adapter)
	parent := h.parent(t, "parent_1")
	started := h.startChild(t, parent, "阻塞任务")

	// 等子回合真正跑起来。
	waitForCond(t, func() bool {
		a, ok := h.registry.Get(started.ChildID)
		return ok && a.Status() == "running"
	})

	// 错误的 durable 父地址。
	if err := h.subs.Interrupt(started.ChildID, SubagentInterruptAuthority{Kind: "user", ParentSessionID: "other_parent"}); err == nil {
		t.Fatal("wrong durable parent must be rejected")
	}
	// 无关祖先。
	stranger := h.parent(t, "stranger")
	if err := h.subs.Interrupt(started.ChildID, SubagentInterruptAuthority{Kind: "ancestor", Agent: stranger}); err == nil {
		t.Fatal("non-descendant ancestor must be rejected")
	}
	// 自指。
	if err := h.subs.Interrupt(started.ChildID, SubagentInterruptAuthority{Kind: "ancestor", Agent: h.agentOf(t, started.ChildID)}); err == nil {
		t.Fatal("self interrupt must be rejected")
	}
	// 合法中断：回合取消结束；子随后被结算 watcher 处置（waiting 判定
	// 为空），所以观察到的终态是"已消失"。
	if err := h.subs.Interrupt(started.ChildID, SubagentInterruptAuthority{Kind: "ancestor", Agent: parent}); err != nil {
		t.Fatal(err)
	}
	waitForCond(t, func() bool {
		_, ok := h.registry.Get(started.ChildID)
		return !ok
	})
	// 中断后父收到结算交代（子已 settled → 处置）。
	waitForCond(t, func() bool {
		return len(messagesOf(parent.Session(), llm.SourceSubagentSettled)) > 0
	})
	_ = adapter
	close(adapter.release)
}

// TestSendMessage: send_message between adjacent Agents (dsh
// sendMessage). A running child's message steers into its idle parent as
// a new turn; the parent's message steers into the running child's next
// step. Both carry the agent-message source and a lead-in naming the
// sender; anyone else is refused.
func TestSendMessage(t *testing.T) {
	adapter := &blockContAdapter{release: make(chan struct{})}
	h := bootContinuable(t, adapter)
	parent := h.parent(t, "parent_1")
	started := h.startChild(t, parent, "数字数任务")
	waitForCond(t, func() bool {
		a, ok := h.registry.Get(started.ChildID)
		return ok && a.Status() == "running"
	})
	child := h.agentOf(t, started.ChildID)

	// Child → parent.
	up, err := h.subs.SendMessage(child, parent.ID(), []llm.ContentBlock{llm.NewTextBlock("WORDS=153")}, context.Background())
	if err != nil || up == "" {
		t.Fatalf("child→parent: id=%q err=%v", up, err)
	}
	waitForCond(t, func() bool { return len(messagesOf(parent.Session(), llm.SourceAgentMessage)) > 0 })
	got := messagesOf(parent.Session(), llm.SourceAgentMessage)[0]
	if got.ID != up || got.Source.SenderSessionID != child.ID() || got.Source.Form != llm.SourceFormRelay {
		t.Fatalf("parent received %+v", got)
	}
	if lead := got.Content[0].Text; lead != "Agent "+child.ID()+" sent a message: " || got.Content[1].Text != "WORDS=153" {
		t.Fatalf("content = %+v", got.Content)
	}

	// Parent → child: steered into the running child's next step.
	down, err := h.subs.SendMessage(parent, started.ChildID, []llm.ContentBlock{llm.NewTextBlock("also count lines")}, context.Background())
	if err != nil || down == "" {
		t.Fatalf("parent→child: id=%q err=%v", down, err)
	}

	// Strangers are refused both ways.
	stranger := h.parent(t, "stranger")
	if _, err := h.subs.SendMessage(stranger, started.ChildID, []llm.ContentBlock{llm.NewTextBlock("x")}, context.Background()); err == nil {
		t.Fatal("a non-parent must not reach the child")
	}
	if _, err := h.subs.SendMessage(stranger, parent.ID(), []llm.ContentBlock{llm.NewTextBlock("x")}, context.Background()); err == nil {
		t.Fatal("a non-child must not reach the parent")
	}

	close(adapter.release)
	waitForCond(t, func() bool { return len(messagesOf(child.Session(), llm.SourceAgentMessage)) > 0 })
	steered := messagesOf(child.Session(), llm.SourceAgentMessage)[0]
	if steered.ID != down || steered.Content[0].Text != "Agent "+parent.ID()+" sent a message: " {
		t.Fatalf("child received %+v", steered)
	}
	waitForCond(t, func() bool {
		_, ok := h.registry.Get(started.ChildID)
		return !ok
	})
}

// TestSettlementNoticeKeepsOnlyClosingText: the notice carries the child's
// nonempty text blocks only (dsh createSettlementMessage).
func TestSettlementNoticeKeepsOnlyClosingText(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	parent := h.parent(t, "parent_1")
	h.startChild(t, parent, "收尾")
	waitForCond(t, func() bool { return len(messagesOf(parent.Session(), llm.SourceSubagentSettled)) > 0 })
	for _, b := range messagesOf(parent.Session(), llm.SourceSubagentSettled)[0].Content {
		if b.Type != llm.BlockText || b.Text == "" {
			t.Fatalf("settlement notice carries a non-text or empty block: %+v", b)
		}
	}
}

// TestDrainDescendants: host-owned parents stop their continuable
// descendants while unrelated trees remain live.
func TestDrainDescendants(t *testing.T) {
	adapter := &blockContAdapter{release: make(chan struct{})}
	h := bootContinuable(t, adapter)
	parent := h.parent(t, "parent_1")
	other := h.parent(t, "parent_2")
	childA := h.startChild(t, parent, "要停的")
	childB := h.startChild(t, other, "无关的")
	waitForCond(t, func() bool {
		a, ok := h.registry.Get(childA.ChildID)
		b, ok2 := h.registry.Get(childB.ChildID)
		return ok && a.Status() == "running" && ok2 && b.Status() == "running"
	})

	if err := h.subs.DrainDescendants([]agent.Agent{parent}); err != nil {
		t.Fatal(err)
	}
	waitForCond(t, func() bool {
		_, ok := h.registry.Get(childA.ChildID)
		return !ok
	})
	// 无关树存活。
	if b, ok := h.registry.Get(childB.ChildID); !ok || b.Status() != "running" {
		st := ""
		if ok {
			st = b.Status()
		}
		t.Fatalf("unrelated tree must remain live (present=%v status=%q)", ok, st)
	}
	close(adapter.release)
	waitForCond(t, func() bool {
		_, ok := h.registry.Get(childB.ChildID)
		return !ok
	})
}

// TestStartContinuableWithoutPersistenceRejected: the manager fails loud
// without the persistence service (it is mounted in the harness, so this
// exercises the provider-capability rejection instead — a one-shot-only
// provider cannot establish continuable children).
func TestStartContinuableCapabilityRejected(t *testing.T) {
	h := bootContinuable(t, &contTextAdapter{})
	parent := h.parent(t, "parent_1")
	// 注册一个没有 PrepareContinuable 的 provider。
	oneShot := &oneShotOnlyProvider{name: "oneshot"}
	if _, err := h.subs.RegisterProvider(oneShot); err != nil {
		t.Fatal(err)
	}
	_, err := h.subs.StartContinuable(&ContinuableStartSpec{
		Provider: "oneshot",
		Label:    "x",
		Request: &StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("任务")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	if err == nil {
		t.Fatal("provider without prepareContinuable must be rejected")
	}
}

// fakeContinuableProvider is a test provider with the continuable
// capability; one-shot Start is unused by these tests.
type fakeContinuableProvider struct{ name string }

func (p *fakeContinuableProvider) Name() string { return p.name }
func (p *fakeContinuableProvider) Capabilities() Capabilities {
	return Capabilities{DepthLimit: true, ToolFilter: true, Persona: true}
}
func (p *fakeContinuableProvider) InheritsParentContext() bool { return false }
func (p *fakeContinuableProvider) Start(req *ResolvedStartRequest) (*Run, error) {
	return nil, fmt.Errorf("fake provider: one-shot unused")
}
func (p *fakeContinuableProvider) PrepareContinuable(req *ContinuableCreateRequest) (ContinuableCreateSpec, error) {
	return ContinuableCreateSpec{}, nil
}

// oneShotOnlyProvider is a Provider without the continuable capability.
type oneShotOnlyProvider struct{ name string }

func (p *oneShotOnlyProvider) Name() string                { return p.name }
func (p *oneShotOnlyProvider) Capabilities() Capabilities  { return Capabilities{} }
func (p *oneShotOnlyProvider) InheritsParentContext() bool { return false }
func (p *oneShotOnlyProvider) Start(req *ResolvedStartRequest) (*Run, error) {
	return nil, nil
}

// ---- helpers ----

func (h *contHarness) agentOf(t *testing.T, id string) agent.Agent {
	t.Helper()
	a, ok := h.registry.Get(id)
	if !ok {
		t.Fatalf("agent %q not live", id)
	}
	return a
}

func textOfBlock(b llm.ContentBlock) string {
	return b.Text
}

func waitForCond(t *testing.T, cond func() bool) {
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

// TestFollowupDeliverySteerVsQueue pins dsh deliverSubagentPrompt
// delivery: "steer" joins the busy child's running turn at its next step
// (one turn in total), "queue" waits for a later turn (two turns).
func TestFollowupDeliverySteerVsQueue(t *testing.T) {
	for _, c := range []struct {
		delivery string
		turns    int
	}{{"steer", 1}, {"queue", 2}} {
		t.Run(c.delivery, func(t *testing.T) {
			adapter := &blockContAdapter{release: make(chan struct{})}
			h := bootContinuable(t, adapter)
			parent := h.parent(t, "parent_1")
			started := h.startChild(t, parent, "忙碌任务")
			var child agent.Agent
			waitForCond(t, func() bool {
				a, ok := h.registry.Get(started.ChildID)
				child = a
				return ok && a.Status() == "running"
			})
			sess := child.Session()
			// The first model call is in flight: the initial prompt is
			// claimed, so the follow-up meets a busy turn.
			waitForCond(t, func() bool {
				for _, ev := range sess.Events() {
					if ev.Type == "request/header" {
						return true
					}
				}
				return false
			})
			if _, err := h.subs.Followup(parent, started.ChildID, []llm.ContentBlock{llm.NewTextBlock("补充")}, SubagentFollowupOptions{
				Source: llm.Source{Kind: llm.SourceUser, RpcID: "req-1"}, Signal: context.Background(), Delivery: c.delivery,
			}); err != nil {
				t.Fatal(err)
			}
			close(adapter.release)
			waitForCond(t, func() bool {
				_, ok := h.registry.Get(started.ChildID)
				return !ok
			})
			turns, rpc := 0, false
			for _, ev := range sess.Events() {
				switch ev.Type {
				case "turn/start":
					turns++
				case "user/message":
					raw, _ := json.Marshal(ev.Data)
					rpc = rpc || strings.Contains(string(raw), `"rpcId":"req-1"`)
				}
			}
			if turns != c.turns {
				t.Fatalf("%s delivery ran %d turns, want %d", c.delivery, turns, c.turns)
			}
			if !rpc {
				t.Fatal("accepted message lost its source.rpcId")
			}
		})
	}
}
