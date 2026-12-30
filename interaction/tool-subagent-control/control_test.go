package toolsubagentcontrol

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/subagent"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"

	agentloop "go-harness/core/agent-loop"
	subagentinprocess "go-harness/core/subagent-inprocess"
)

type home struct{ dir string }

func (h home) SessionsDirPath() string { return h.dir }

// textAdapter answers every call with plain text.
type textAdapter struct{}

func (a *textAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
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

// blockAdapter blocks one call until released.
type blockAdapter struct {
	release chan struct{}
	calls   int
}

func (a *blockAdapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	a.calls++
	if a.calls == 1 {
		select {
		case <-ctx.Done():
			return llm.NewLlmError(llm.CodeProvider, "aborted")
		case <-a.release:
		}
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

func bootControl(t *testing.T, adapter llm.Adapter) (*cordis.Context, *agent.AgentRegistry, *tools.ToolRuntime, *subagent.Runtime) {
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
	mount(subagentinprocess.PluginSpawn(), nil)
	mount(Plugin(), nil)
	mount(ListAgentsPlugin(), nil)

	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test"}, adapter); err != nil {
		t.Fatal(err)
	}
	registry, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	subs, _ := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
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

func executeTool(t *testing.T, toolls *tools.ToolRuntime, name, agentID string, args losslessjson.Value) (tools.ExecutionResult, error) {
	t.Helper()
	def, ok := toolls.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	return toolls.ExecuteDef(def, tools.ExecutionInput{
		CallID:    "c1",
		Name:      name,
		Arguments: args,
		AgentID:   agentID,
		Signal:    context.Background(),
	})
}

// TestSendMessageTool: the control tool delivers a follow-up to a
// continuable child through the parent's authority.
func TestSendMessageTool(t *testing.T) {
	ctx, registry, toolls, subs := bootControl(t, &textAdapter{})
	parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	started, err := subs.StartContinuable(&subagent.ContinuableStartSpec{
		Provider: "spawn",
		Label:    "后台任务",
		Request: &subagent.StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("任务")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 等子结算后再送（冷续路径）。
	waitFor(t, func() bool {
		_, ok := registry.Get(started.ChildID)
		return !ok
	})
	res, err := executeTool(t, toolls, "send_message", "parent_1", losslessjson.MustUnmarshal([]byte(
		`{"agent_id":"`+started.ChildID+`","message":"继续干活"}`)))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := res.Value.(map[string]any)
	if id, _ := rec["messageId"].(string); id == "" {
		t.Fatalf("send_message value = %+v", res.Value)
	}
	if got := res.Content[0].Text; got != "message delivered to agent "+started.ChildID {
		t.Fatalf("render = %q", got)
	}
	// 非 agent 调用方被拒（工具体错误 → isError 结果，非 Go error）。
	res, err = executeTool(t, toolls, "send_message", "no_such_agent", losslessjson.MustUnmarshal([]byte(
		`{"agent_id":"x","message":"y"}`)))
	if err != nil || !res.IsError {
		t.Fatalf("send_message without a calling agent must fail: %+v, %v", res, err)
	}
}

// TestSendMessageToolChildToParent: a resident continuable child answers
// its parent through the same send_message tool (dsh sendToParent), and
// its initial task told it to (dsh withContinuableReturnGuidance).
func TestSendMessageToolChildToParent(t *testing.T) {
	adapter := &blockAdapter{release: make(chan struct{})}
	ctx, registry, toolls, subs := bootControl(t, adapter)
	parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	started, err := subs.StartContinuable(&subagent.ContinuableStartSpec{
		Provider: "spawn",
		Label:    "count",
		Request: &subagent.StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("count the words")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	child, ok := registry.Get(started.ChildID)
	if !ok {
		t.Fatal("child not live")
	}

	// The initial task ends with the return guidance naming the parent.
	waitFor(t, func() bool { return len(userMessages(child.Session(), llm.SourceUser)) > 0 })
	task := userMessages(child.Session(), llm.SourceUser)[0]
	if last := task.Content[len(task.Content)-1].Text; !strings.Contains(last, `send_message({ agent_id: "parent_1"`) {
		t.Fatalf("initial task lacks the return guidance: %+v", task.Content)
	}

	res, err := executeTool(t, toolls, "send_message", started.ChildID, losslessjson.MustUnmarshal([]byte(
		`{"agent_id":"parent_1","message":"WORDS=153"}`)))
	if err != nil || res.IsError {
		t.Fatalf("child→parent send_message: %+v, %v", res, err)
	}
	waitFor(t, func() bool { return len(userMessages(parent.Session(), llm.SourceAgentMessage)) > 0 })
	got := userMessages(parent.Session(), llm.SourceAgentMessage)[0]
	if got.Source.SenderSessionID != started.ChildID || got.Content[1].Text != "WORDS=153" {
		t.Fatalf("parent received %+v", got)
	}
	close(adapter.release)
}

func userMessages(s *session.Session, kind string) []llm.Message {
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
		if json.Unmarshal(raw, &m) == nil && m.Source.Kind == kind {
			out = append(out, m)
		}
	}
	return out
}

// TestInterruptAgentTool: the control tool interrupts a busy child under
// the ancestor authority.
func TestInterruptAgentTool(t *testing.T) {
	adapter := &blockAdapter{release: make(chan struct{})}
	ctx, registry, toolls, subs := bootControl(t, adapter)
	parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	started, err := subs.StartContinuable(&subagent.ContinuableStartSpec{
		Provider: "spawn",
		Label:    "阻塞任务",
		Request: &subagent.StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("任务")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		a, ok := registry.Get(started.ChildID)
		return ok && a.Status() == "running"
	})
	res, err := executeTool(t, toolls, "interrupt_agent", "parent_1", losslessjson.MustUnmarshal([]byte(
		`{"agent_id":"`+started.ChildID+`"}`)))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := res.Value.(map[string]any)
	if accepted, _ := rec["accepted"].(bool); !accepted {
		t.Fatalf("interrupt value = %+v", res.Value)
	}
	okDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(okDeadline) {
		if child, ok := registry.Get(started.ChildID); !ok {
			close(adapter.release)
			return
		} else {
			t.Logf("child still live: status=%s", child.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child %q still registered after interrupt", started.ChildID)
}

// TestListAgentsTool: the control tool lists continuable children only,
// with status derived from the live registry; one-shot children are
// omitted from the model-facing rows.
func TestListAgentsTool(t *testing.T) {
	ctx, registry, toolls, subs := bootControl(t, &textAdapter{})
	parent, err := registry.Create(ctx, agent.CreateAgentOptions{ID: "parent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	started, err := subs.StartContinuable(&subagent.ContinuableStartSpec{
		Provider: "spawn",
		Label:    "后台任务",
		Request: &subagent.StartRequest{
			Parent: parent,
			Prompt: []llm.ContentBlock{llm.NewTextBlock("任务")},
			Signal: context.Background(),
		},
		Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 子还活着：status running（或 idle 视时序）；列出时必须有该行。
	waitFor(t, func() bool {
		res, err := executeTool(t, toolls, "list_agents", "parent_1", losslessjson.MustUnmarshal([]byte(`{"scope":"children"}`)))
		if err != nil || res.IsError {
			return false
		}
		arr, _ := res.Value.([]any)
		for _, raw := range arr {
			m, _ := raw.(map[string]any)
			if m["id"] == started.ChildID && m["kind"] == "child" {
				return true
			}
		}
		return false
	})
	// 非 agent 调用方被拒。
	res, err := executeTool(t, toolls, "list_agents", "no_such_agent", losslessjson.MustUnmarshal([]byte(`{}`)))
	if err != nil || !res.IsError {
		t.Fatalf("list_agents without a calling agent must fail: %+v, %v", res, err)
	}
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
