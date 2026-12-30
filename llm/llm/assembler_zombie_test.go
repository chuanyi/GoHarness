package llm

import (
	"strings"
	"testing"
)

// Repro: when an adapter sends block-start (tool_use) at index N, the
// assembler must NOT emit an empty text block at index N in Blocks().
func TestAssembler_NoZombieTextBlock_OnToolUseStart(t *testing.T) {
	a := NewBlockAssembler()
	// Step 1: text preamble
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "I'll search"})
	// Step 2: tool_use at index 1 — block-start creates a.text[1] = {blockType:"tool-call"}
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 1, BlockType: BlockToolCall})
	a.Add(StreamChunk{Type: ChunkToolCallDelta, Index: 1, CallID: "c1", CallName: "web_search", ArgumentsDelta: `{"q":1}`})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 0,
		Block: &ContentBlock{Type: BlockText, Text: "I'll search"},
	})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 1,
		Block: &ContentBlock{Type: BlockToolCall, CallID: "c1", CallName: "web_search", Arguments: `{"q":1}`},
	})
	blocks := a.Blocks()
	t.Logf("got %d blocks:", len(blocks))
	for i, b := range blocks {
		t.Logf("  [%d] type=%s text=%q name=%s", i, b.Type, b.Text, b.CallName)
	}
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != BlockText || blocks[0].Text != "I'll search" {
		t.Errorf("block[0] = %+v, want text 'I'll search'", blocks[0])
	}
	if blocks[1].Type != BlockToolCall {
		t.Errorf("block[1] = %+v, want tool-call", blocks[1])
	}
	// Specifically: no empty text block at index 1
	for i, b := range blocks {
		if b.Type == BlockText && strings.TrimSpace(b.Text) == "" {
			t.Errorf("block[%d] is an empty text block — that's the bug", i)
		}
	}
}
