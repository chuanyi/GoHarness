package llm

import (
	"strings"
	"testing"
)

// TestAssembler_InterruptedBlocks_Text: a stream that finalized a text
// block before cancel yields that block verbatim.
func TestAssembler_InterruptedBlocks_Text(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "partial"})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 0,
		Block: &ContentBlock{Type: BlockText, Text: "partial"},
	})
	blocks := a.InterruptedBlocks()
	if len(blocks) != 1 {
		t.Fatalf("len = %d, want 1", len(blocks))
	}
	if blocks[0].Type != BlockText || blocks[0].Text != "partial" {
		t.Errorf("block[0] = %+v, want text 'partial'", blocks[0])
	}
}

// TestAssembler_InterruptedBlocks_EmptyText: a no-op text delta (zero
// whitespace content) is dropped; an open builder with no deltas also
// drops. Returns nil so runStep's len-blocks > 0 gate skips the
// interrupted message entirely.
func TestAssembler_InterruptedBlocks_EmptyText(t *testing.T) {
	cases := []struct {
		name string
		add  func(*BlockAssembler)
	}{
		{
			"empty delta",
			func(a *BlockAssembler) {
				a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
				a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: ""})
			},
		},
		{
			"whitespace only",
			func(a *BlockAssembler) {
				a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
				a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "   \n\t  "})
			},
		},
		{
			"block-start no deltas",
			func(a *BlockAssembler) {
				a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
			},
		},
		{
			"closed empty block",
			func(a *BlockAssembler) {
				a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
				a.Add(StreamChunk{
					Type:  ChunkBlockEnd,
					Index: 0,
					Block: &ContentBlock{Type: BlockText, Text: ""},
				})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewBlockAssembler()
			tc.add(a)
			if got := a.InterruptedBlocks(); len(got) != 0 {
				t.Errorf("got %d blocks, want 0: %+v", len(got), got)
			}
		})
	}
}

// TestAssembler_InterruptedBlocks_ReasoningKept: reasoning blocks survive
// InterruptedBlocks (the front-end renders them as the same streamed
// prefix; the "已停止" marker is appended after them).
func TestAssembler_InterruptedBlocks_ReasoningKept(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockReasoning})
	a.Add(StreamChunk{Type: ChunkReasoningDelta, Index: 0, Text: "thinking..."})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 0,
		Block: &ContentBlock{Type: BlockReasoning, Text: "thinking..."},
	})
	blocks := a.InterruptedBlocks()
	if len(blocks) != 1 {
		t.Fatalf("len = %d, want 1", len(blocks))
	}
	if blocks[0].Type != BlockReasoning {
		t.Errorf("block[0].Type = %s, want reasoning", blocks[0].Type)
	}
	if blocks[0].Text != "thinking..." {
		t.Errorf("block[0].Text = %q, want thinking...", blocks[0].Text)
	}
}

// TestAssembler_InterruptedBlocks_ToolCallDropped: a tool_call block (even
// half-built) is dropped; InterruptedBlocks cannot synthesize a tool/result
// for an undispatched call, and shipping a tool_call to the next request
// would corrupt replay.
func TestAssembler_InterruptedBlocks_ToolCallDropped(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "before"})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 0,
		Block: &ContentBlock{Type: BlockText, Text: "before"},
	})
	// Half-built tool_use: arguments JSON is partial.
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 1, BlockType: BlockToolCall})
	a.Add(StreamChunk{Type: ChunkToolCallDelta, Index: 1, CallID: "c1", CallName: "web_search", ArgumentsDelta: `{"q":"parti`})
	blocks := a.InterruptedBlocks()
	if len(blocks) != 1 {
		t.Fatalf("len = %d, want 1 (tool_call dropped)", len(blocks))
	}
	if blocks[0].Type != BlockText || blocks[0].Text != "before" {
		t.Errorf("block[0] = %+v, want text 'before'", blocks[0])
	}
}

// TestAssembler_InterruptedBlocks_StreamOrder: interleaved
// text/reasoning blocks are returned in stream arrival order (mirroring
// Blocks()'s a.order semantics — see comments at BlockAssembler.order).
func TestAssembler_InterruptedBlocks_StreamOrder(t *testing.T) {
	a := NewBlockAssembler()
	// Stream order: reasoning@1, text@0 (text arrives later with lower
	// index — the openaicompat hardcoded text=0/reasoning=1 case).
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 1, BlockType: BlockReasoning})
	a.Add(StreamChunk{Type: ChunkReasoningDelta, Index: 1, Text: "reason"})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 1,
		Block: &ContentBlock{Type: BlockReasoning, Text: "reason"},
	})
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "text"})
	a.Add(StreamChunk{
		Type:  ChunkBlockEnd,
		Index: 0,
		Block: &ContentBlock{Type: BlockText, Text: "text"},
	})
	blocks := a.InterruptedBlocks()
	if len(blocks) != 2 {
		t.Fatalf("len = %d, want 2", len(blocks))
	}
	if blocks[0].Type != BlockReasoning || blocks[1].Type != BlockText {
		t.Errorf("order = [%s, %s], want [reasoning, text] (stream order)",
			blocks[0].Type, blocks[1].Type)
	}
	// sanity: text content is preserved.
	for _, b := range blocks {
		if strings.TrimSpace(b.Text) == "" {
			t.Errorf("block %+v has empty text", b)
		}
	}
}
