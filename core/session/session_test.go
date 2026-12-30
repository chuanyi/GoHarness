package session

import (
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// msgWrap is the assistant/message event payload shape used by the loop.
type msgWrap struct {
	Message llm.Message `json:"message"`
}

func TestPrepareGetAndEvents(t *testing.T) {
	ctx := cordis.New()
	store := NewStore(ctx)

	created := 0
	var events []Event
	if _, err := cordis.On(ctx, SessionCreated, func(p CreatedPayload) {
		created++
		if p.Session == nil {
			t.Error("nil session in payload")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.On(ctx, SessionEvent, func(p EventPayload) { events = append(events, p.Event) }); err != nil {
		t.Fatal(err)
	}

	s := store.Prepare("sess_1", PrepareOptions{Cwd: "E:\\work"})
	if created != 1 {
		t.Fatalf("session/created fired %d times, want 1", created)
	}
	if got, ok := store.Get("sess_1"); !ok || got != s {
		t.Fatal("store.Get failed")
	}
	if s.Header().Version != 0 || s.Header().ID != "sess_1" || s.Header().Cwd != "E:\\work" {
		t.Fatalf("header wrong: %+v", s.Header())
	}

	s.Append("user/message", llm.NewUserMessage("你好"))
	s.Append("turn/start", map[string]any{"turn": 1})
	if len(events) != 2 {
		t.Fatalf("session/event fired %d times, want 2", len(events))
	}
	log := s.Events()
	if len(log) != 2 || log[0].Seq != 0 || log[1].Seq != 1 || log[0].Type != "user/message" {
		t.Fatalf("log wrong: %+v", log)
	}
	// 消息类事件必须带 surfaceOp:'append'（官方客户端会话视图的渲染前提）。
	if !log[0].SurfaceOp.Append {
		t.Fatalf("user/message missing surfaceOp: %+v", log[0])
	}
	if !log[1].SurfaceOp.isZero() {
		t.Fatalf("turn/start must not carry surfaceOp: %+v", log[1])
	}

	store.Dispose("sess_1")
	if _, ok := store.Get("sess_1"); ok {
		t.Fatal("session still present after dispose")
	}
}

func TestAppendIsLossless(t *testing.T) {
	ctx := cordis.New()
	store := NewStore(ctx)
	s := store.Prepare("sess_1", PrepareOptions{})

	s.Append("tool/result", map[string]any{"n": 9007199254740993})
	ev := s.Events()[0]
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("big int64 corrupted in session log: %s", raw)
	}
}

func TestSurfaceFold(t *testing.T) {
	ctx := cordis.New()
	store := NewStore(ctx)
	s := store.Prepare("sess_1", PrepareOptions{})

	userMsg := llm.NewUserMessage("帮我加待办")
	s.Append("user/message", userMsg)
	s.Append("assistant/message", msgWrap{Message: llm.Message{
		ID:   "a1",
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			{Type: llm.BlockToolCall, CallID: "c1", CallName: "todo.add", Arguments: `{"text":"x"}`},
		},
		Source: llm.Source{Kind: llm.SourceModel, Provider: "mock", Model: "m"},
	}})
	s.Append("tool/call", map[string]any{"callId": "c1", "name": "todo.add", "arguments": map[string]any{"text": "x"}})
	s.Append("tool/result", struct {
		CallID  string             `json:"callId"`
		Content []llm.ContentBlock `json:"content"`
		IsError bool               `json:"isError"`
	}{CallID: "c1", Content: []llm.ContentBlock{llm.NewTextBlock("已添加")}})
	s.Append("assistant/message", msgWrap{Message: llm.Message{
		ID:      "a2",
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.NewTextBlock("完成")},
		Source:  llm.Source{Kind: llm.SourceModel, Provider: "mock", Model: "m"},
	}})

	surface := s.Surface()
	if len(surface) != 4 {
		t.Fatalf("surface has %d messages, want 4: %+v", len(surface), surface)
	}
	// user, assistant(tool-call), tool-result(tool, V4), assistant(final)
	if surface[0].Role != llm.RoleUser || surface[0].ID != userMsg.ID {
		t.Fatalf("surface[0]: %+v", surface[0])
	}
	if surface[1].Role != llm.RoleAssistant || surface[1].Content[0].Type != llm.BlockToolCall {
		t.Fatalf("surface[1]: %+v", surface[1])
	}
	if surface[2].Role != llm.RoleTool || surface[2].Source.Kind != llm.SourceTool ||
		surface[2].Source.CallID != "c1" || surface[2].ToolCallID != "c1" {
		t.Fatalf("surface[2]: %+v", surface[2])
	}
	if surface[2].Content[0].Type != llm.BlockText || surface[2].Content[0].Text != "已添加" {
		t.Fatalf("tool-result content: %+v", surface[2].Content)
	}
	if surface[3].Role != llm.RoleAssistant || surface[3].Content[0].Text != "完成" {
		t.Fatalf("surface[3]: %+v", surface[3])
	}
}

// TestSurfaceFoldWithReplace 覆盖 dsh 折叠语义：replace 遮蔽区间、折叠
// 生成代计数、sourceEventSeqs 出处校验、非法操作拒绝。
func TestSurfaceFoldWithReplace(t *testing.T) {
	ctx := cordis.New()
	store := NewStore(ctx)
	s := store.Prepare("sess_surface", PrepareOptions{})

	msg := func() llm.Message { return llm.NewUserMessage("x") }
	m1, m2, m3 := msg(), msg(), msg()
	ev1 := s.Append("user/message", m1)
	ev2 := s.Append("user/message", m2)
	ev3 := s.Append("user/message", m3)
	s.Append("turn/start", map[string]any{"turn": 1}) // 非 surface：不折叠

	if nodes := s.SurfaceNodes(); len(nodes) != 3 {
		t.Fatalf("nodes = %v", nodes)
	}
	// 把 m1..m2 换成摘要节点 m4。
	m4 := msg()
	op := SurfaceOp{Replace: true, Start: ev1.Seq, End: ev2.Seq}
	ev4, err := s.AppendSurface("user/message", m4, op, []int64{ev1.Seq, ev2.Seq})
	if err != nil {
		t.Fatal(err)
	}
	if s.ReplaceGeneration() != 1 {
		t.Fatalf("replaceGeneration = %d, want 1", s.ReplaceGeneration())
	}
	if nodes := s.SurfaceNodes(); len(nodes) != 2 || nodes[0] != ev4.Seq || nodes[1] != ev3.Seq {
		t.Fatalf("nodes after replace = %v", nodes)
	}
	if msgs := s.Surface(); len(msgs) != 2 || msgs[0].ID != m4.ID || msgs[1].ID != m3.ID {
		t.Fatalf("surface messages wrong: %+v", msgs)
	}

	// 非法操作：start 不在 surface → 拒绝且不写日志。
	if _, err := s.AppendSurface("user/message", msg(),
		SurfaceOp{Replace: true, Start: 99, End: ev3.Seq}, []int64{99}); err == nil {
		t.Fatal("replace with missing start accepted")
	}
	// 非法操作：sourceEventSeqs 未覆盖全部被遮蔽节点 → 拒绝。
	if _, err := s.AppendSurface("user/message", msg(),
		SurfaceOp{Replace: true, Start: ev4.Seq, End: ev3.Seq}, []int64{ev4.Seq}); err == nil {
		t.Fatal("replace with incomplete provenance accepted")
	}
	// 非法操作：非 surface 类型带 surfaceOp → 拒绝。
	if _, err := s.AppendSurface("turn/start", map[string]any{"turn": 2}, SurfaceOp{Append: true}, nil); err == nil {
		t.Fatal("non-surface event with surfaceOp accepted")
	}
	if got := len(s.Events()); got != 5 {
		t.Fatalf("events = %d, want 5 (all rejected appends left no trace)", got)
	}
}

// TestFromLogRebuildsSurface 覆盖 resume 路径：日志重放恢复折叠。
func TestFromLogRebuildsSurface(t *testing.T) {
	ctx := cordis.New()
	store := NewStore(ctx)
	s := store.Prepare("sess_rebuild", PrepareOptions{})
	ev1 := s.Append("user/message", llm.NewUserMessage("a"))
	ev2 := s.Append("user/message", llm.NewUserMessage("b"))
	replacement := llm.NewUserMessage("c")
	_, err := s.AppendSurface("user/message", replacement,
		SurfaceOp{Replace: true, Start: ev1.Seq, End: ev2.Seq}, []int64{ev1.Seq, ev2.Seq})
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := FromLog(s.Header(), s.Events())
	if rebuilt.ReplaceGeneration() != 1 {
		t.Fatalf("rebuilt replaceGeneration = %d", rebuilt.ReplaceGeneration())
	}
	if msgs := rebuilt.Surface(); len(msgs) != 1 || msgs[0].ID != replacement.ID {
		t.Fatalf("rebuilt surface = %+v", msgs)
	}
}
