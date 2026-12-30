// ScriptedAdapter is the deterministic LLM transport used by testkit
// (Phase C.2; see docs/testing.md §3.1). It is the Go analog of
// dsh dsh-llm-mock-server's scripted transport (the per-scenario
// `scriptedChunks` array): one ScriptedAdapter plays N turns in order, each
// turn is a slice of llm.StreamChunk (or a scripted error / hang), and
// every byte it yields goes through the real llm.StreamChunk protocol so
// downstream assembler / projection / token-meter code paths run unchanged.
//
// # Why ScriptedAdapter and not an HTTP mock
//
// Phase B.2's boundary management depends on the wire-shape being exercised
// by the real encoder/decoder (see docs/testing.md §4). An
// HTTP mock server would skip the encoder's content-block shape, the
// adapter's chunk ordering, and the runtime's error normalization — all of
// which are real bugs we've shipped. ScriptedAdapter lives inside the LLM
// runtime so the encoder / decoder / projection / assembler all see the
// same bytes they see in production.
//
// # Usage
//
//	ad := testkit.NewScripted(testkit.Turns(
//	    testkit.TextTurn("hi"),
//	    testkit.ToolTurn("call_1", "echo", `{"message":"hello"}`),
//	    testkit.TextTurn("done."),
//	))
//	h := testkit.Boot(t, testkit.WithAdapter(ad))
//
// # Hang-after
//
// Set `HangAfter` to a positive N to drop the Nth chunk silently — the
// loop's cancel-mid-stream path then surfaces, which is what Phase C.1's
// session-cancel snapshot exercises.
package testkit

import (
	"context"
	"sync"
	"sync/atomic"

	"go-harness/llm/llm"
)

// TurnScript is one scripted model turn (one Adapter.Stream invocation).
//
//   - Chunks is the ordered stream of llm.StreamChunk the adapter yields.
//     The runtime normalizes whatever shape Chunks carries, so a turn
//     that omits the terminal finish chunk surfaces as a hung stream
//     (the runtime reports it as finish=aborted when the context is
//     canceled).
//   - Err short-circuits the turn with an error before Chunks. Empty Err
//     means "use Chunks".
type TurnScript struct {
	Err    string // non-empty → return NewLlmError(CodeProvider, Err)
	Chunks []llm.StreamChunk
}

// ScriptedAdapter plays a deterministic turn list. It is safe for
// concurrent Stream() calls: a mutex serializes the turn cursor so two
// goroutines see distinct turns. (The runtime only ever calls Stream
// once at a time per session, but tests that drive multiple sessions
// from a single Boot are common enough that we make this explicit.)
type ScriptedAdapter struct {
	// Turns is the queue of turns the adapter plays, in order. The (N+1)th
	// Stream call replays Turns[N%len(Turns)]; tests that need a "stop after
	// N turns" path set Len()=N and let the runtime fail (the cancel-mid-stream
	// path uses HangAfter instead).
	Turns []TurnScript
	// HangAfter drops the Nth chunk from the current turn before yielding it
	// to the runtime. Positive N — 0 disables. The dropped chunk is silently
	// consumed so the runtime observes a stream that just stops, mirroring a
	// network drop. The harness exposes this through WithHangAfter(...).
	HangAfter int

	mu    sync.Mutex
	calls atomic.Int64
}

// NewScripted builds a ScriptedAdapter from a slice of turn scripts.
func NewScripted(turns ...TurnScript) *ScriptedAdapter {
	return &ScriptedAdapter{Turns: turns}
}

// Calls returns the total number of times Stream has been invoked. Tests
// assert this to verify "the loop really drove the model" without leaking
// the internal counter.
func (s *ScriptedAdapter) Calls() int64 { return s.calls.Load() }

// ProviderInfo implements llm.Adapter as the testkit default. Tests that
// need a different provider string override the adapter directly.
func (s *ScriptedAdapter) ProviderInfo(_ string) llm.ProviderInfo {
	return llm.ProviderInfo{ID: "testkit", Name: "Testkit Scripted"}
}

// Stream implements llm.Adapter.
func (s *ScriptedAdapter) Stream(ctx context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	s.calls.Add(1)
	s.mu.Lock()
	if len(s.Turns) == 0 {
		s.mu.Unlock()
		// Empty script → hang until ctx is canceled. The cancel snapshot
		// fixture uses this so the runtime never resolves a turn end.
		<-ctx.Done()
		return ctx.Err()
	}
	idx := int(s.calls.Load()-1) % len(s.Turns)
	turn := s.Turns[idx]
	s.mu.Unlock()

	if turn.Err != "" {
		return llm.NewLlmError(llm.CodeProvider, turn.Err)
	}
	for i, ch := range turn.Chunks {
		if s.HangAfter > 0 && i+1 == s.HangAfter {
			<-ctx.Done()
			return ctx.Err()
		}
		if err := yield(ch); err != nil {
			return err
		}
	}
	return nil
}

// --- convenience constructors (textTurn / toolTurn) ---

// TextTurn returns a TurnScript that streams one text block and finishes
// with reason=stop. Index 0 is the canonical text-block index (the loop's
// assembler expects text on index 0 — see llm/types.go:433-435).
func TextTurn(text string) TurnScript {
	return TurnScript{Chunks: []llm.StreamChunk{
		{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText},
		{Type: llm.ChunkTextDelta, Index: 0, Text: text},
		{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: text}},
		{Type: llm.ChunkFinish, Index: 0, Reason: llm.FinishStop},
	}}
}

// ReasoningTextTurn streams one reasoning block followed by one text block
// and finishes with reason=stop. The reasoning block lands on index 1 (per
// the dsh StreamChunk union convention) and the text block on index 0 —
// the assembler pairs them as the dsh Reason+Text pair.
func ReasoningTextTurn(reasoning, text string) TurnScript {
	return TurnScript{Chunks: []llm.StreamChunk{
		{Type: llm.ChunkBlockStart, Index: 1, BlockType: llm.BlockReasoning},
		{Type: llm.ChunkReasoningDelta, Index: 1, Text: reasoning},
		{Type: llm.ChunkBlockEnd, Index: 1, Block: &llm.ContentBlock{Type: llm.BlockReasoning, Text: reasoning}},
		{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText},
		{Type: llm.ChunkTextDelta, Index: 0, Text: text},
		{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockText, Text: text}},
		{Type: llm.ChunkFinish, Index: 0, Reason: llm.FinishStop},
	}}
}

// ToolTurn returns a TurnScript that streams one tool-call block and
// finishes with reason=tool-calls. Arguments is the raw JSON string the
// model would have produced (the adapter's responsibility is to keep it as
// a JSON-encoded string, not parsed JSON — see llm/types.go:35).
func ToolTurn(callID, name, arguments string) TurnScript {
	return TurnScript{Chunks: []llm.StreamChunk{
		{Type: llm.ChunkToolCallDelta, Index: 0, CallID: callID, CallName: name, ArgumentsDelta: arguments},
		{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.ContentBlock{Type: llm.BlockToolCall, CallID: callID, CallName: name, Arguments: arguments}},
		{Type: llm.ChunkFinish, Index: 0, Reason: llm.FinishToolCalls},
	}}
}

// ErrTurn returns a TurnScript that aborts with an LlmError
// (CodeProvider + the supplied message) before yielding any chunks.
// Tests that need a non-CodeProvider code build the turn by hand.
func ErrTurn(message string) TurnScript {
	return TurnScript{Err: message}
}

// free-form ScriptedAdapter usage example kept here as a doc-only example;
// the actual test is in core/testkit/llm_test.go.
