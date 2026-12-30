package session

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
)

// captureHandler is a minimal slog.Handler that buffers records for tests.
type captureHandler struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	// 写出 message + 所有 attrs（含 reason / seq / session）。
	_, err := h.buf.WriteString("msg=" + r.Message + "\n")
	r.Attrs(func(a slog.Attr) bool {
		_, _ = h.buf.WriteString(a.Key + "=" + a.Value.String() + "\n")
		return true
	})
	return err
}
func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }

func newSessionWithCapture(t *testing.T) (*cordis.Context, *captureHandler) {
	t.Helper()
	ctx := cordis.New()
	cap := &captureHandler{}
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "capture",
		Apply: func(actx *cordis.Context, _ any) error {
			_, err := actx.LoggerExporter(cap)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount capture plugin: %v", err)
	}
	return ctx, cap
}

// Regression test: tool/result 事件 data 形状异常（callId 字段类型错 /
// schema 不匹配）时，Surface() 不再静默 continue 把消息丢出 surface。
// 之前的行为是会让 assistant.tool_calls 失去响应 → DeepSeek 400
// "insufficient tool messages following tool_calls message"。
//
// 修复：decode 失败时 log.Warn + 插入占位 tool 消息（isError=true，
// 用前一条 assistant tool_call.id 兜底让 wire 上 tool_call_id 不空）。
func TestVerify_ToolResultDecodeFailure_EmitsPlaceholder(t *testing.T) {
	ctx, cap := newSessionWithCapture(t)
	st := NewStore(ctx)
	sess := st.Prepare("test_decode_failure", PrepareOptions{})

	sess.Append("user/message", llm.NewUserMessage("帮我加待办"))
	sess.Append("assistant/message", map[string]any{
		"turn": 1, "step": 1,
		"message": llm.NewAssistantMessage([]llm.ContentBlock{
			{Type: llm.BlockToolCall, CallID: "call_xyz", CallName: "todo.add", Arguments: `{"text":"x"}`},
		}, llm.Source{Kind: llm.SourceModel, Provider: "p", Model: "m"}),
	})
	// data 形状异常：callId 类型错
	sess.Append("tool/result", map[string]any{
		"turn":   1,
		"step":   1,
		"callId": 12345, // <-- int，期望 string
		"name":   "todo.add",
	})

	surface := sess.Surface()
	t.Logf("surface length: %d", len(surface))
	for i, m := range surface {
		t.Logf("  [%d] role=%s source.kind=%s source.callId=%q", i, m.Role, m.Source.Kind, m.Source.CallID)
	}

	// 修复后：surface 必有 3 条（user + assistant + 占位 tool），不再 2 条
	if len(surface) != 3 {
		t.Fatalf("REGRESSION: surface has %d messages, want 3 (user + assistant + placeholder tool)", len(surface))
	}

	// 占位 tool 消息必须有 tool_call_id（从前一条 assistant 兜底）
	placeholder := surface[2]
	if placeholder.Source.Kind != llm.SourceTool {
		t.Fatalf("placeholder must have Source.Kind=tool, got %q", placeholder.Source.Kind)
	}
	if placeholder.Source.CallID != "call_xyz" {
		t.Fatalf("placeholder tool_call_id = %q, want call_xyz (inferred from preceding assistant)", placeholder.Source.CallID)
	}

	// 必须 log.Warn 暴露 seq，让 user 能 grep log 找到源事件
	logged := cap.buf.String()
	t.Logf("log output: %s", logged)
	if !strings.Contains(logged, "tool/result unusable") {
		t.Fatalf("REGRESSION: corrupt tool/result was not logged: %s", logged)
	}
}

// Regression test: tool/result 事件 data 是 nil（旧 migration 损坏 / 写入失败）
// 时，Surface() 落到 legacy fallback 但产物不应是 Source.CallID="" 的废消息。
// 修复：legacy 形状缺 callId 同样 log + 占位（用前一条 assistant 兜底）。
func TestVerify_ToolResultNilData_EmitsPlaceholder(t *testing.T) {
	ctx, cap := newSessionWithCapture(t)
	st := NewStore(ctx)
	sess := st.Prepare("test_nil_data", PrepareOptions{})

	sess.Append("user/message", llm.NewUserMessage("hi"))
	sess.Append("assistant/message", map[string]any{
		"turn": 1, "step": 1,
		"message": llm.NewAssistantMessage([]llm.ContentBlock{
			{Type: llm.BlockToolCall, CallID: "call_abc", CallName: "noop", Arguments: `{}`},
		}, llm.Source{Kind: llm.SourceModel}),
	})
	sess.Append("tool/result", nil)

	surface := sess.Surface()
	for i, m := range surface {
		t.Logf("  [%d] role=%s source.kind=%s source.callId=%q", i, m.Role, m.Source.Kind, m.Source.CallID)
	}

	// 修复后：surface 必有 3 条
	if len(surface) != 3 {
		t.Fatalf("REGRESSION: surface has %d messages, want 3 (placeholder emitted)", len(surface))
	}

	// 占位必须从前一条 assistant 兜底拿到 call_id
	placeholder := surface[2]
	if placeholder.Source.Kind != llm.SourceTool {
		t.Fatalf("placeholder must have Source.Kind=tool, got %q", placeholder.Source.Kind)
	}
	if placeholder.Source.CallID != "call_abc" {
		t.Fatalf("placeholder tool_call_id = %q, want call_abc (inferred from preceding assistant)", placeholder.Source.CallID)
	}

	// 必须 log
	logged := cap.buf.String()
	if !strings.Contains(logged, "legacy shape missing callId") {
		t.Fatalf("REGRESSION: missing-callId legacy shape was not logged: %s", logged)
	}
}

// 边界 case: 占位场景没有前一条 assistant tool_call → fallback 到空 call_id，
// DeepSeek 仍 400 但 logger 留下 seq。这是已知限制——损坏数据无法重建准确
// 关联，宁可让 DeepSeek 拒（用户可见）也不要静默吞。
func TestVerify_ToolResultDecodeFailure_NoPrecedingAssistant_EmptyPlaceholderCallID(t *testing.T) {
	ctx, cap := newSessionWithCapture(t)
	st := NewStore(ctx)
	sess := st.Prepare("test_no_preceding", PrepareOptions{})

	// 只 append tool/result（无前导 assistant tool_call）
	sess.Append("tool/result", map[string]any{"turn": 1, "step": 1, "callId": 12345})

	surface := sess.Surface()
	if len(surface) != 1 {
		t.Fatalf("surface has %d, want 1 (the placeholder)", len(surface))
	}
	if surface[0].Source.CallID != "" {
		t.Fatalf("expected empty call_id fallback, got %q", surface[0].Source.CallID)
	}
	if !strings.Contains(cap.buf.String(), "tool/result unusable") {
		t.Fatalf("expected warn log: %s", cap.buf.String())
	}
}
