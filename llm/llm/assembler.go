package llm

import (
	"strings"
)

// BlockAssembler assembles stream chunks into ordered ContentBlocks (the Go
// port of dsh BlockAssembler in packages/llm/llm/src/assembler.ts).
//
// Text/reasoning deltas accumulate per index; tool-call deltas accumulate per
// call id. block-end carries the authoritative assembled block. Any builder
// still open when Blocks() is called is finalized from its partial content,
// so a truncated stream still yields what it produced.
//
// Output order is **stream arrival order**, not index-sorted ASC: a text/reasoning
// block that arrives first on the wire is emitted first by Blocks(), regardless
// of the numeric value of its index. This mirrors dsh's TS assembler, which
// tracks insertion order in `order: number[]` and walks it in `assembled()`.
// An earlier Go port used `slices.Sort(indexes)` which silently flipped
// reasoning-before-text into text-before-reasoning whenever an adapter
// assigned the higher index to reasoning (e.g. openaicompat's hardcoded
// text=0/reasoning=1); see TestAssembler_OpenAICompat_ReasoningBeforeText.
type BlockAssembler struct {
	text    map[int]*textBuilder
	tools   map[string]*toolBuilder
	toolSeq []string // call ids in first-seen order

	// order tracks text/reasoning indexes in stream arrival order.
	// `seen` keeps track-amortized dedup so the first Add of each index
	// records its position exactly once.
	order []int
	seen  map[int]bool

	finalText  map[int]ContentBlock
	finalTools map[string]ContentBlock
}

type textBuilder struct {
	blockType string
	text      strings.Builder
}

type toolBuilder struct {
	callID   string
	callName string
	args     strings.Builder
}

// NewBlockAssembler creates an empty assembler.
func NewBlockAssembler() *BlockAssembler {
	return &BlockAssembler{
		text:       map[int]*textBuilder{},
		tools:      map[string]*toolBuilder{},
		seen:       map[int]bool{},
		finalText:  map[int]ContentBlock{},
		finalTools: map[string]ContentBlock{},
	}
}

// trackIndex records ch.Index as a new arrival, returning true the first time.
// Safe to call repeatedly for the same index.
func (a *BlockAssembler) trackIndex(idx int) bool {
	if a.seen[idx] {
		return false
	}
	a.seen[idx] = true
	a.order = append(a.order, idx)
	return true
}

// Add consumes one stream chunk.
func (a *BlockAssembler) Add(ch StreamChunk) {
	switch ch.Type {
	case ChunkBlockStart:
		// tool_call's block-start is informational: the actual content
		// accumulates in a.tools[callID] via ChunkToolCallDelta, and the
		// authoritative assembled block arrives at ChunkBlockEnd keyed by
		// call id. Do NOT create an a.text[index] entry for tool_call —
		// Blocks() iterates a.text indexes and would render such an entry
		// as an empty text block (since finalText[index] is never set for
		// tool_use). Reproduced by TestAssembler_NoZombieTextBlock.
		if ch.BlockType != BlockText && ch.BlockType != BlockReasoning {
			return
		}
		if a.text[ch.Index] == nil {
			a.text[ch.Index] = &textBuilder{blockType: ch.BlockType}
		}
		a.trackIndex(ch.Index)
	case ChunkTextDelta, ChunkReasoningDelta:
		b := a.text[ch.Index]
		if b == nil {
			b = &textBuilder{blockType: blockTypeOf(ch.Type)}
			a.text[ch.Index] = b
		}
		a.trackIndex(ch.Index)
		b.text.WriteString(ch.Text)
	case ChunkToolCallDelta:
		b := a.tools[ch.CallID]
		if b == nil {
			b = &toolBuilder{callID: ch.CallID}
			a.tools[ch.CallID] = b
			a.toolSeq = append(a.toolSeq, ch.CallID)
		}
		if ch.CallName != "" {
			b.callName = ch.CallName
		}
		b.args.WriteString(ch.ArgumentsDelta)
	case ChunkBlockEnd:
		if ch.Block == nil {
			return
		}
		if ch.Block.Type == BlockToolCall {
			a.finalTools[ch.Block.CallID] = *ch.Block
		} else {
			a.finalText[ch.Index] = *ch.Block
			a.trackIndex(ch.Index)
		}
	}
}

func blockTypeOf(chunkType string) string {
	if chunkType == ChunkReasoningDelta {
		return BlockReasoning
	}
	return BlockText
}

// Blocks finalizes any open builders and returns the assembled blocks in
// order: text/reasoning blocks in **stream arrival order** (recorded in
// `a.order`), then tool-call blocks in first-seen order.
func (a *BlockAssembler) Blocks() []ContentBlock {
	var out []ContentBlock

	for _, i := range a.order {
		if b, ok := a.finalText[i]; ok {
			out = append(out, b)
			continue
		}
		tb := a.text[i]
		if tb == nil {
			continue
		}
		out = append(out, tb.render())
	}

	for _, id := range a.toolSeq {
		if b, ok := a.finalTools[id]; ok {
			out = append(out, b)
			continue
		}
		out = append(out, a.tools[id].render())
	}
	return out
}

// InterruptedBlocks returns the streamed prefix that can be safely
// finalized when the turn is canceled mid-stream (dsh
// BlockAssembler.interruptedBlocks, packages/llm/llm/src/assembler.ts:184-194).
//
// Behavior:
//   - text / reasoning blocks are kept in stream order (via a.order,
//     matching Blocks()'s stream-arrival-order semantics), regardless of
//     whether their block-end chunk arrived before the cancel;
//   - tool-call blocks are dropped (the caller cannot synthesize a
//     tool/result for a half-built arguments JSON, and shipping an
//     undispatched tool_call to the next request would corrupt replay);
//   - text blocks whose accumulated text trims to "" are dropped (a
//     no-op delta that streamed before cancel but produced nothing
//     visible).
//
// Used by agent-loop on cancel-mid-stream to write
// `assistant/message {interrupted: true}` carrying exactly the
// user-visible prefix.
func (a *BlockAssembler) InterruptedBlocks() []ContentBlock {
	var out []ContentBlock
	for _, i := range a.order {
		var block ContentBlock
		if b, ok := a.finalText[i]; ok {
			block = b
		} else if tb := a.text[i]; tb != nil {
			block = tb.render()
		} else {
			continue
		}
		if block.Type != BlockText && block.Type != BlockReasoning {
			continue
		}
		if strings.TrimSpace(block.Text) == "" {
			continue
		}
		out = append(out, block)
	}
	return out
}

func (b *textBuilder) render() ContentBlock {
	if b.blockType == BlockReasoning {
		return NewReasoningBlock(b.text.String())
	}
	return NewTextBlock(b.text.String())
}

func (b *toolBuilder) render() ContentBlock {
	return ContentBlock{
		Type:      BlockToolCall,
		CallID:    b.callID,
		CallName:  b.callName,
		Arguments: b.args.String(),
	}
}
