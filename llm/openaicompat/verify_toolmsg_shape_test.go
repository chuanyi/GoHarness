package openaicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

// Regression test: 空 tool result content 必须在 wire 上写出 "content":""，
// 不能让 omitempty 把整个字段吃掉。DeepSeek/OpenAI 严格要求 tool 消息有
// content 字段，缺字段直接 400（"insufficient tool messages" 或
// "missing content"）。
//
// 历史 bug：openaicompat wireMessage.Content 有 omitempty tag，空 content
// → 字段被吃掉 → DeepSeek 400。fix：去掉 omitempty，并在 user/tool 分支显式
// wm.Content = ""。
func TestVerify_EmptyToolResultContent_AlwaysEmitsContentField(t *testing.T) {
	msgs := []llm.Message{
		llm.NewUserMessage("hi"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				{Type: llm.BlockToolCall, CallID: "c1", CallName: "noop", Arguments: `{}`},
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
		llm.NewToolResultMessage("c1", nil, false),
	}
	wire, err := mapMessages(msgs, "", nil, true)
	if err != nil {
		t.Fatalf("mapMessages: %v", err)
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	t.Logf("wire body: %s", string(raw))

	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	var toolMsg map[string]any
	for _, m := range parsed {
		if m["role"] == "tool" {
			toolMsg = m
			break
		}
	}
	if toolMsg == nil {
		t.Fatalf("no tool message in wire: %s", string(raw))
	}
	if _, hasContent := toolMsg["content"]; !hasContent {
		t.Fatalf("REGRESSION: tool message lost content field (DeepSeek would 400): %v", toolMsg)
	}
	if toolMsg["content"] != "" {
		t.Fatalf("expected empty-string content, got %v", toolMsg["content"])
	}
}

// Regression test: image-only tool result 在 wire 上不能丢图片数据。
// 当前 mapMessages 只取工具结果第一个内容块的 .Text，image block 没 .Text
// → wire content=""。图片数据被静默吞，是更深层的 bug，本测试先固定
// "至少 content 字段不丢" 的不变量；图片序列化是 follow-up。
func TestVerify_ToolResultNonTextFirstBlock_PreservesContentField(t *testing.T) {
	msgs := []llm.Message{
		llm.NewUserMessage("hi"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				{Type: llm.BlockToolCall, CallID: "c1", CallName: "render", Arguments: `{}`},
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
		llm.NewToolResultMessage("c1", []llm.ContentBlock{
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "img-1", MediaType: "image/png", Bytes: 12}),
		}, false),
	}
	wire, err := mapMessages(msgs, "", nil, true)
	if err != nil {
		t.Fatalf("mapMessages: %v", err)
	}
	raw, _ := json.Marshal(wire)
	t.Logf("wire body (image-only result): %s", string(raw))

	if !strings.Contains(string(raw), `"role":"tool"`) {
		t.Fatalf("no tool message in wire: %s", string(raw))
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	var toolMsg map[string]any
	for _, m := range parsed {
		if m["role"] == "tool" {
			toolMsg = m
		}
	}
	if _, ok := toolMsg["content"]; !ok {
		t.Fatalf("REGRESSION: tool message lost content field: %v", toolMsg)
	}
	// 图片数据本应该 follow-up 序列化为 image_url parts；当前 mapMessages
	// 只接 text first block，图片丢失。固化为 known issue，下个 PR 处理。
	t.Logf("known follow-up: image-only result currently serializes as empty content (image data lost)")
}
