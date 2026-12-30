package llm

import (
	"testing"
)

// Contract: BlockAssembler emits text/reasoning blocks in **stream arrival
// order**, not in numeric index order. The Go port used to call
// `slices.Sort(indexes)` ASC, which silently flipped reasoning-before-text
// into text-before-reasoning whenever an adapter assigned the higher index
// to reasoning (e.g. openaicompat's hardcoded text=0/reasoning=1, fixed in
// the same patch to use a chunkSeq counter for first-seen ordering).
//
// Mirrors dsh TS `BlockAssembler` (`assembler.ts:135-150`), where `assembled()`
// walks `this.order: number[]` (insertion-order) rather than sorting.

// Reasoning first on the wire → reasoning comes out first.
func TestAssembler_PreservesArrivalOrder_ReasoningFirst(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockReasoning})
	a.Add(StreamChunk{Type: ChunkReasoningDelta, Index: 0, Text: "thinking"})
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 1, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 1, Text: "answer"})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockReasoning, Text: "thinking"}})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 1, Block: &ContentBlock{Type: BlockText, Text: "answer"}})

	blocks := a.Blocks()
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != BlockReasoning {
		t.Errorf("block[0] = %+v, want BlockReasoning (arrived first on the wire)", blocks[0])
	}
	if blocks[1].Type != BlockText {
		t.Errorf("block[1] = %+v, want BlockText", blocks[1])
	}
}

// Text first on the wire → text comes out first. (Note: this is the order the
// Go port's old sort-ASC behavior also produced — the difference only shows
// up when reasoning streams first, which is the user-visible bug.)
func TestAssembler_PreservesArrivalOrder_TextFirst(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "answer"})
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 1, BlockType: BlockReasoning})
	a.Add(StreamChunk{Type: ChunkReasoningDelta, Index: 1, Text: "thinking"})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockText, Text: "answer"}})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 1, Block: &ContentBlock{Type: BlockReasoning, Text: "thinking"}})

	blocks := a.Blocks()
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != BlockText {
		t.Errorf("block[0] = %+v, want BlockText (arrived first on the wire)", blocks[0])
	}
	if blocks[1].Type != BlockReasoning {
		t.Errorf("block[1] = %+v, want BlockReasoning", blocks[1])
	}
}

// Non-monotonic indexes (e.g. reasoning@5 arrives before text@2). The old
// sort-ASC behavior would emit text first in this case even though reasoning
// streamed first — the exact user-visible bug. Insertion-order keeps them
// in arrival order regardless of numeric index.
func TestAssembler_PreservesArrivalOrder_NonMonotonicIndexes(t *testing.T) {
	a := NewBlockAssembler()
	// reasoning first, with index 5 (not 0)
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 5, BlockType: BlockReasoning})
	a.Add(StreamChunk{Type: ChunkReasoningDelta, Index: 5, Text: "thinking"})
	// text second, with index 2 (lower than reasoning's 5!)
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 2, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 2, Text: "answer"})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 5, Block: &ContentBlock{Type: BlockReasoning, Text: "thinking"}})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 2, Block: &ContentBlock{Type: BlockText, Text: "answer"}})

	blocks := a.Blocks()
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != BlockReasoning {
		t.Errorf("block[0] = %+v, want BlockReasoning (arrived first; insertion-order beats sort-ASC)", blocks[0])
	}
	if blocks[1].Type != BlockText {
		t.Errorf("block[1] = %+v, want BlockText", blocks[1])
	}
}

// block-end-only protocol (delta-less): a chunk without preceding deltas
// must still register the index in arrival order.
func TestAssembler_PreservesArrivalOrder_BlockEndOnly(t *testing.T) {
	a := NewBlockAssembler()
	// Some adapters emit only block-end without preceding block-start or
	// deltas (e.g. when the wire shape carries the authoritative final block
	// but no streaming marker). The assembler must still place these blocks
	// in arrival order.
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockReasoning, Text: "thinking"}})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 1, Block: &ContentBlock{Type: BlockText, Text: "answer"}})

	blocks := a.Blocks()
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != BlockReasoning {
		t.Errorf("block[0] = %+v, want BlockReasoning (block-end arrival order)", blocks[0])
	}
	if blocks[1].Type != BlockText {
		t.Errorf("block[1] = %+v, want BlockText", blocks[1])
	}
}

// Anthropic-style mirror: the dsh upstream places reasoning at Index=0
// (the first content block), text at Index=1. Both the old sort-ASC and the
// new insertion-order logic preserve this — included as a sanity check.
func TestAssembler_Anthropic_ReasoningAtIndexZero(t *testing.T) {
	a := NewBlockAssembler()
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockReasoning})
	a.Add(StreamChunk{Type: ChunkReasoningDelta, Index: 0, Text: "thinking"})
	a.Add(StreamChunk{Type: ChunkBlockStart, Index: 1, BlockType: BlockText})
	a.Add(StreamChunk{Type: ChunkTextDelta, Index: 1, Text: "answer"})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 0, Block: &ContentBlock{Type: BlockReasoning, Text: "thinking"}})
	a.Add(StreamChunk{Type: ChunkBlockEnd, Index: 1, Block: &ContentBlock{Type: BlockText, Text: "answer"}})

	blocks := a.Blocks()
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != BlockReasoning {
		t.Errorf("block[0] = %+v, want BlockReasoning", blocks[0])
	}
	if blocks[1].Type != BlockText {
		t.Errorf("block[1] = %+v, want BlockText", blocks[1])
	}
}
