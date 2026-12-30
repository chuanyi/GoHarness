package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestStreamChunkIndexAlwaysOnWire 钉住 wire 契约：dsh StreamChunk 联合的
// 每个分支都要求 index: number，text 块的 index=0 也不例外。若被 omitempty
// 省略，客户端 updateChunk 的 blocks[chunk.index] 落到 blocks[undefined]，
// 文本块永不渲染（曾导致"thinking 流式正常、正文不流式"的线上缺陷）。
func TestStreamChunkIndexAlwaysOnWire(t *testing.T) {
	chunks := []StreamChunk{
		{Type: ChunkBlockStart, Index: 0, BlockType: BlockText},
		{Type: ChunkTextDelta, Index: 0, Text: "你好"},
		{Type: ChunkReasoningDelta, Index: 1, Text: "思考"},
		{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockText, Text: "你好"}},
		{Type: ChunkToolCallDelta, CallID: "c1", CallName: "list_dir", ArgumentsDelta: `{}`},
	}
	for _, ch := range chunks {
		raw, err := json.Marshal(ch)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		idx, present := m["index"]
		if !present {
			t.Fatalf("%s: index 字段缺失（客户端会落到 blocks[undefined]）: %s", ch.Type, raw)
		}
		if f, ok := idx.(float64); !ok || f < 0 {
			t.Fatalf("%s: index 非法: %v", ch.Type, idx)
		}
	}
	// usage/finish 无块索引概念，但带 index:0 也无害：客户端按 type 分发。
	raw, _ := json.Marshal(StreamChunk{Type: ChunkFinish, Reason: FinishStop})
	if !strings.Contains(string(raw), `"index":0`) {
		t.Fatalf("finish chunk 应携带 index:0（统一序列化）: %s", raw)
	}
}
