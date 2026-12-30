package openaicompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go-harness/llm/llm"
)

// End-to-end repro for the "compact-mode 已思考 click → thinking 在
// assistant text 之后" frontend symptom.
//
// Wire: DeepSeek / OpenAI Chat Completions style — text and reasoning stream
// as parallel delta fields in the same choice.
//
//	delta.content           → openaicompat emits Index=0, BlockText
//	delta.reasoning_content → openaicompat emits Index=1, BlockReasoning
//
// Bug chain:
//  1. openaicompat.go:346-367 hardcodes text=0 / reasoning=1
//  2. assembler.go:116  slices.Sort(indexes) sorts ASC
//  3. final Blocks()     = [text, reasoning]
//
// Downstream: assistant.message lands on the wire with content[0]=text,
// content[1]=reasoning; AssistantMarkdown renders blocks in array order, so
// in compact mode the folded "已思考" button reveals thinking AFTER the answer.
//
// This test drives openaicompat.Stream against a fake SSE server, captures
// the chunk stream, runs it through BlockAssembler, and asserts the final
// order.  The Anthropic equivalent (openairesponses, anthropicmessages) does
// NOT hit this because their adapters assign reasoning the lower index.
//
// Before fix: Blocks() = [text "answer", reasoning "thinking"]
// After  fix: Blocks() = [reasoning "thinking", text "answer"]
func TestStream_ReasoningPlusText_FinalBlockOrder(t *testing.T) {
	const sse = `data: {"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking"}}]}

data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}

data: [DONE]

`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	var chunks []llm.StreamChunk
	err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "deepseek-reasoner",
			System:   "",
			Messages: []llm.Message{llm.NewUserMessage("q")},
		},
		ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	// Replay the captured chunks through a fresh BlockAssembler so we assert
	// the exact downstream effect (assistant.message.content order).
	a := llm.NewBlockAssembler()
	for _, c := range chunks {
		a.Add(c)
	}
	blocks := a.Blocks()
	t.Logf("got %d blocks:", len(blocks))
	for i, b := range blocks {
		t.Logf("  [%d] type=%s text=%q", i, b.Type, b.Text)
	}
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(blocks))
	}
	if blocks[0].Type != llm.BlockReasoning {
		t.Errorf("block[0] = %+v, want BlockReasoning (compact-mode 已思考 must render before answer)", blocks[0])
	}
	if blocks[1].Type != llm.BlockText {
		t.Errorf("block[1] = %+v, want BlockText", blocks[1])
	}
}

// Companion: the bug is independent of which delta streams first on the wire.
// openaicompat.go:346-367 hardcodes text=0 / reasoning=1 regardless of order,
// so even when reasoning_content arrives BEFORE content, reasoning still gets
// Index=1 and text still gets Index=0.  A correct "first-seen → lowest-index"
// assignment would put reasoning at Index=0 here (since it streamed first).
//
// Before fix: BlockStart(reasoning) Index=1, BlockStart(text) Index=0   ← bug
// After  fix: BlockStart(reasoning) Index=0, BlockStart(text) Index=1
func TestStream_ReasoningDeltaFirst_ReasoningMustGetLowerIndex(t *testing.T) {
	const sse = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}

data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}

data: [DONE]

`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	var chunks []llm.StreamChunk
	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "deepseek-reasoner",
			Messages: []llm.Message{llm.NewUserMessage("q")},
		},
		ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	// Find BlockStart chunks and report which index each was assigned.
	starts := map[int]string{}
	for _, c := range chunks {
		if c.Type == llm.ChunkBlockStart {
			starts[c.Index] = c.BlockType
		}
	}
	for idx, kind := range starts {
		t.Logf("BlockStart: Index=%d BlockType=%s", idx, kind)
	}
	// Correct expectation: reasoning streamed first → lowest index.
	if starts[0] != llm.BlockReasoning {
		t.Errorf("BlockStart[0] = %q, want %q (reasoning streamed first; should get lowest index so compact-mode 已思考 renders before answer)", starts[0], llm.BlockReasoning)
	}
	if starts[1] != llm.BlockText {
		t.Errorf("BlockStart[1] = %q, want %q", starts[1], llm.BlockText)
	}
}

// Tool-call-delta and text-delta must not share a wire Index — sharing would
// overwrite the FE assistant-step reducer's blocks[chunk.index] entry, flip
// state.visibleBlocks 1→0 mid-stream, and trip the assembler "withdrew
// materialized target chat" throw. The chunkSeq allocator used by text and
// reasoning must extend to tool-call blocks too.
//
// Companion to TestStream_ReasoningPlusText_FinalBlockOrder (which proves
// text+reasoning ordering); this one proves cross-type index uniqueness for
// tool-call interleaving, which is the regression the 8a3d84c0 fix only half
// mirrored.
func TestStream_TextThenToolCall_IndexesMustNotCollide(t *testing.T) {
	// text → text → tool-call → finish. The tool-call's wire index must NOT
	// be 0 (where text lives); it must come from the same chunkSeq counter
	// text uses on first-seen.
	const sse = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"我先"}}]}

data: {"choices":[{"index":0,"delta":{"content":"答半句"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_00_T","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"/r\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}

data: [DONE]

`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	var chunks []llm.StreamChunk
	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "any",
			Messages: []llm.Message{llm.NewUserMessage("x")},
		},
		ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	// Index ranges per chunk type.
	textIdx := []int{}
	toolIdx := []int{}
	toolEndIdx := -1
	for _, c := range chunks {
		switch c.Type {
		case llm.ChunkTextDelta:
			textIdx = append(textIdx, c.Index)
		case llm.ChunkToolCallDelta:
			toolIdx = append(toolIdx, c.Index)
		case llm.ChunkBlockEnd:
			if c.Block != nil && c.Block.Type == llm.BlockToolCall {
				toolEndIdx = c.Index
			}
		}
	}

	// Every tool-call-delta index must exceed every text-delta index (text
	// was first-seen and claimed the lower slot). Before the fix this would
	// be 0 == 0.
	for _, ti := range toolIdx {
		for _, xi := range textIdx {
			if ti == xi {
				t.Errorf("tool-call-delta Index=%d collides with text-delta Index=%d — wire shape would overwrite the FE text block and trip the assembler throw", ti, xi)
			}
		}
	}

	// finish() must close the tool-call block at the same index the deltas
	// used; mismatch would land the assembled block in the wrong slot.
	if toolEndIdx < 0 {
		t.Fatalf("no tool-call ChunkBlockEnd yielded; chunks=%+v", chunks)
	}
	for _, ti := range toolIdx {
		if ti != toolEndIdx {
			t.Errorf("tool-call ChunkBlockEnd Index=%d does not match tool-call-delta Index=%d", toolEndIdx, ti)
		}
	}
}

// OpenAI SSE allows parallel tool-calls in one delta.tool_calls array. Both
// must get distinct wire indices — and distinct from text/reasoning indices.
// Cross-bucket uniqueness is the FE invariant; lock it down at the adapter.
func TestStream_ConcurrentToolCalls_IndexesMustBeUnique(t *testing.T) {
	const sse = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"先"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_A","type":"function","function":{"name":"fn_a","arguments":"{}"}},{"index":1,"id":"call_B","type":"function","function":{"name":"fn_b","arguments":"{}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}

data: [DONE]

`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	var chunks []llm.StreamChunk
	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "any",
			Messages: []llm.Message{llm.NewUserMessage("x")},
		},
		ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	idxToCall := map[int]string{}
	textIdx := -1
	for _, c := range chunks {
		switch c.Type {
		case llm.ChunkTextDelta:
			textIdx = c.Index
		case llm.ChunkToolCallDelta:
			if prev, ok := idxToCall[c.Index]; ok && prev != c.CallID {
				t.Errorf("tool-call-delta Index=%d shared by callIDs %q and %q", c.Index, prev, c.CallID)
			}
			idxToCall[c.Index] = c.CallID
		}
	}
	if len(idxToCall) != 2 {
		t.Errorf("expected 2 distinct tool-call indices, got %d (%v)", len(idxToCall), idxToCall)
	}
	for idx, callID := range idxToCall {
		if idx == textIdx {
			t.Errorf("tool-call-delta Index=%d (callID=%s) collides with text-delta Index=%d", idx, callID, textIdx)
		}
	}
}
