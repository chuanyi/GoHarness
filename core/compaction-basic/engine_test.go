package compactionbasic

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/compaction"
	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// fakeAgent implements agent.Agent for compaction tests.
type fakeAgent struct {
	sess   *session.Session
	status string
	opts   agent.CreateAgentOptions
	actx   *cordis.Context
}

func (a *fakeAgent) ID() string                                            { return "fake" }
func (a *fakeAgent) Ctx() *cordis.Context                                  { return a.actx }
func (a *fakeAgent) Session() *session.Session                             { return a.sess }
func (a *fakeAgent) Options() agent.CreateAgentOptions                     { return a.opts }
func (a *fakeAgent) Selection() *agent.ModelSelectionRef                   { return nil }
func (a *fakeAgent) Status() string                                        { return a.status }
func (a *fakeAgent) Send(llm.Message) error                                { return nil }
func (a *fakeAgent) Followup(llm.Message) error                            { return nil }
func (a *fakeAgent) Cancel() error                                         { return nil }
func (a *fakeAgent) CancelWithCause(agent.AgentCancelCause) error          { return nil }
func (a *fakeAgent) CancelKeepInbox() error                                { return nil }
func (a *fakeAgent) CancelKeepInboxWithCause(agent.AgentCancelCause) error { return nil }
func (a *fakeAgent) WhenIdle() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (a *fakeAgent) RemoveInboxItem(string) bool                   { return false }
func (a *fakeAgent) EditInboxItem(string, []llm.ContentBlock) bool { return false }
func (a *fakeAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

// newTestSession builds a session with a deterministic conversation:
// 3 turns × (user → assistant) with long padding texts, so the estimator
// prices it well above small test windows.
func newTestSession(t *testing.T, id string) *session.Session {
	t.Helper()
	sess := session.FromLog(session.Header{ID: id}, nil)
	long := strings.Repeat("x", 400) // ~100 tokens per message
	for i := range 3 {
		sess.Append("turn/start", map[string]any{"turn": i + 1})
		sess.Append("user/message", llm.NewUserMessage("问题 "+long))
		sess.Append("assistant/message", map[string]any{"message": llm.Message{
			ID:      "a",
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.NewTextBlock("回答 " + long)},
			Source:  llm.Source{Kind: llm.SourceModel, Provider: "test", Model: "m"},
		}})
		sess.Append("turn/end", map[string]any{"turn": i + 1, "reason": "completed"})
	}
	return sess
}

// shortSummarize is a scripted summarizer returning a small summary.
func shortSummarize(_ []llm.Message, _ string, _ []llm.ToolSchema, _ string, _ context.Context) (summaryResult, error) {
	return summaryResult{
		summary:   []llm.ContentBlock{llm.NewTextBlock("简短的压缩摘要。")},
		rawOutput: []llm.ContentBlock{llm.NewTextBlock("简短的压缩摘要。")},
		provider:  "test",
		model:     "m",
		maxTokens: 8192,
	}, nil
}

func TestCompactRegionTransaction(t *testing.T) {
	sess := newTestSession(t, "s1")
	// 手动事务需要一个已打开... 否：standalone 要求无打开回合——用 turn 模式
	// 前先开一个回合。
	sess.Append("turn/start", map[string]any{"turn": 4})
	nodes := sess.SurfaceNodes()
	start, end := nodes[0], nodes[len(nodes)-1]

	res, err := compactRegion(sess, start, end, "turn", "", shortSummarize, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.ShadowedTokenCount <= 0 || len(res.ShadowedSeqs) != 6 {
		t.Fatalf("result: %+v", res)
	}
	// 事件词汇：start → summary → user/message(replace) → end 连续。
	events := sess.Events()
	tail := events[res.StartSeq:]
	if len(tail) < 4 || tail[0].Type != "compaction/start" || tail[1].Type != "compaction/summary" {
		t.Fatalf("vocabulary wrong: %s %s", tail[0].Type, tail[1].Type)
	}
	if tail[2].Type != "user/message" || !tail[2].SurfaceOp.Replace {
		t.Fatalf("replacement node wrong: %+v", tail[2])
	}
	if tail[3].Type != "compaction/end" {
		t.Fatalf("close marker wrong: %s", tail[3].Type)
	}
	// surface 只剩替换节点。
	if got := sess.SurfaceNodes(); len(got) != 1 || got[0] != tail[2].Seq {
		t.Fatalf("surface after compaction = %v", got)
	}
	if sess.ReplaceGeneration() != 1 {
		t.Fatalf("replaceGeneration = %d", sess.ReplaceGeneration())
	}
	// 摘要节点消息出处是 compaction checkpoint。
	msgs := sess.Surface()
	if len(msgs) != 1 || !compaction.IsCheckpointSource(msgs[0].Source) {
		t.Fatalf("checkpoint message wrong: %+v", msgs)
	}
	if !strings.Contains(msgs[0].Content[0].Text, compaction.CheckpointPreamble[:30]) {
		t.Fatalf("checkpoint framing missing: %q", msgs[0].Content[0].Text[:60])
	}
}

func TestCompactRegionRequiresOpenTurnAndBusyLock(t *testing.T) {
	sess := newTestSession(t, "s2")
	// 无打开回合 → 自动事务拒绝。
	if _, err := compactRegion(sess, 0, 0, "turn", "", shortSummarize, nil, nil); err == nil {
		t.Fatal("automatic compaction without open turn accepted")
	}
	// 有打开回合 → standalone 拒绝（busy）。
	sess.Append("turn/start", map[string]any{"turn": 4})
	nodes := sess.SurfaceNodes()
	if _, err := compactRegion(sess, nodes[0], nodes[len(nodes)-1], "standalone", "", shortSummarize, nil, nil); err == nil {
		t.Fatal("standalone compaction with open turn accepted")
	}
	var me *compaction.ManualCompactionError
	if !errors.As(mustErr(compactRegion(sess, nodes[0], nodes[len(nodes)-1], "standalone", "", shortSummarize, nil, nil)), &me) || me.Code != compaction.CodeBusy {
		t.Fatal("expected busy")
	}
}

func mustErr(_ *compaction.Result, err error) error { return err }

func TestCompactRegionShrinkRejected(t *testing.T) {
	sess := newTestSession(t, "s3")
	sess.Append("turn/start", map[string]any{"turn": 4})
	nodes := sess.SurfaceNodes()
	// 摘要比遮蔽内容还长 → summary 阶段失败，compaction/end 带 error。
	// 遮蔽 ~600 tokens，framed 摘要必须更大。
	big := strings.Repeat("y", 20000)
	_, err := compactRegion(sess, nodes[0], nodes[len(nodes)-1], "turn", "", func(_ []llm.Message, _ string, _ []llm.ToolSchema, _ string, _ context.Context) (summaryResult, error) {
		return summaryResult{summary: []llm.ContentBlock{llm.NewTextBlock(big)}, rawOutput: []llm.ContentBlock{llm.NewTextBlock(big)}, provider: "t", model: "m"}, nil
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "not smaller") {
		t.Fatalf("shrink failure not surfaced: %v", err)
	}
	events := sess.Events()
	last := events[len(events)-1]
	if last.Type != "compaction/end" || !strings.Contains(mustText(last), "not smaller") {
		t.Fatalf("close marker missing error: %+v", last)
	}
	// 失败不留 unmatched start（end 已写）。
	if _, unmatched := entryState(sess); unmatched != nil {
		t.Fatal("failed attempt left the compaction lock active")
	}
}

func mustText(ev session.Event) string {
	raw, _ := losslessMarshal(ev.Data)
	return string(raw)
}

func TestSelectCompactableRangeRetention(t *testing.T) {
	sess := newTestSession(t, "s4")
	m := measure(sess)
	// 保留尾部约 1.5 条消息的预算：起点必须是有界且配平的切点。
	sel, err := selectCompactableRange(sess, m, 150)
	if err != nil {
		t.Fatal(err)
	}
	if sel == nil {
		t.Fatal("expected a compactable range")
	}
	if sel.start != sess.SurfaceNodes()[0] {
		t.Fatalf("range start = %d, want head", sel.start)
	}
	if len(sel.shadowedSeqs) == 0 || len(sel.shadowedSeqs) >= len(m.nodes) {
		t.Fatalf("shadowed %d of %d nodes", len(sel.shadowedSeqs), len(m.nodes))
	}
	// 边界配平校验必须通过。
	if ok, err := compaction.ToolPairingBalancedBefore(sess, sel.start); err != nil || !ok {
		t.Fatalf("start cut unbalanced: %v %v", ok, err)
	}
	if ok, err := compaction.ToolPairingBalancedAfter(sess, sel.end); err != nil || !ok {
		t.Fatalf("end cut unbalanced: %v %v", ok, err)
	}
}

func TestCompactIfNeededPressure(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(llm.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	// 测试适配器：摘要调用返回短文本。
	if _, err := llmrt.RegisterAdapter([]string{"test"}, &sumAdapter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(Plugin(), map[string]any{"contextWindow": 400, "thresholdRatio": 0.5, "retainRatio": 0.1}); err != nil {
		t.Fatal(err)
	}
	eng, _ := cordis.GetAs[*Engine](ctx, "compaction")

	sess := newTestSession(t, "s5")
	a := &fakeAgent{sess: sess, status: "idle", actx: ctx, opts: agent.CreateAgentOptions{Provider: "test", Model: "m"}}
	// 路由目标：写入最近一次 request/header。
	sess.Append("turn/start", map[string]any{"turn": 4})
	sess.Append("request/header", map[string]any{
		"turn": 4, "step": 1,
		"header": map[string]any{"config": map[string]any{"provider": "test", "model": "m"}, "system": "", "tools": []any{}},
	})

	// 总 token 数 ~600 > 阈值 200 → 压缩应发生。
	res, err := eng.CompactIfNeeded(a, compaction.TriggerPressure, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil {
		t.Fatal("pressure compaction did not run")
	}
	if sess.ReplaceGeneration() != 1 {
		t.Fatalf("replaceGeneration = %d", sess.ReplaceGeneration())
	}
	// 压缩后总量必须降到阈值之下（重试循环保证；摘要短）。
	after := measure(sess)
	if after.total >= 200 {
		t.Fatalf("after compaction total = %d, want < 200", after.total)
	}
}

// sumAdapter plays a short summary for any request (the instruction is the
// last user message).
type sumAdapter struct{}

func (s *sumAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "总结：用户在写周报。"}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: "总结：用户在写周报。"}}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

func TestCompactNowBusyAndIdle(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(llm.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test"}, &sumAdapter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(Plugin(), map[string]any{"contextWindow": 400}); err != nil {
		t.Fatal(err)
	}
	eng, _ := cordis.GetAs[*Engine](ctx, "compaction")

	sess := newTestSession(t, "s6")
	a := &fakeAgent{sess: sess, status: "running", actx: ctx, opts: agent.CreateAgentOptions{Provider: "test", Model: "m"}}
	var me *compaction.ManualCompactionError
	if _, err := eng.CompactNow(a, nil, "cmd_1"); !errors.As(err, &me) || me.Code != compaction.CodeBusy {
		t.Fatalf("busy agent: %v", err)
	}
	// idle 且无打开回合 → 成功；standalone 标记 turn:null。
	a.status = "idle"
	res, err := eng.CompactNow(a, nil, "cmd_1")
	if err != nil {
		t.Fatal(err)
	}
	if res == nil {
		t.Fatal("manual compaction did not run")
	}
	events := sess.Events()
	if events[res.StartSeq].Type != "compaction/start" {
		t.Fatalf("start marker: %+v", events[res.StartSeq])
	}
	raw, _ := losslessMarshal(events[res.StartSeq].Data)
	if !strings.Contains(string(raw), `"turn":null`) {
		t.Fatalf("standalone marker must carry turn:null: %s", raw)
	}
	// 锁已释放。剩余 surface 只有 checkpoint 节点本身：再次压缩的新摘要
	// 不可能比遮蔽内容小（同尺寸 → 拒绝，dsh 同语义）。
	if _, err := eng.CompactNow(a, nil, "cmd_2"); !errors.As(err, &me) || me.Code != compaction.CodeSummary {
		t.Fatalf("second manual compaction: want summary rejection, got %v", err)
	}
}

// losslessMarshal renders event data for assertions.
func losslessMarshal(v any) ([]byte, error) {
	return losslessjson.Marshal(v)
}
