// Package tokenmeter is the Go port of @deepseek-ai/dsh-token-meter:
// the replay-aware token measurement service. It registers three
// session-projection units (`tokenUsage` + `contextBreakdown` + `contextPressure`) and
// exposes a fixed-density heuristic for pricing a single message.
//
// Design notes (vs dsh):
//   - `contextPressure` (projection_pressure.go) reads its window from the
//     agent-loop's `request/context` event.
//   - `contextBreakdown.messageTokens` is computed by naive fold over
//     surface-eligible events rather than the O(1) shadow-price
//     protocol dsh uses. A compaction `surfaceOp: replace` therefore
//     preserves the previous messageTokens (matches dsh "replacement
//     without a claim preserves the previous total"); the difference
//     from dsh is only that this go-harness path does not consume a
//     claim and cannot shrink the figure by a logged shadow price.
//   - `estimateContent` / `estimateMessage` mirror dsh's fixed
//     heuristic exactly (4 chars/token, 4 block overhead, 4 role
//     overhead). CJK / JSON-schema under-pricing is preserved as a
//     known approximation gap.
package tokenmeter

import (
	"encoding/json"

	"go-harness/llm/llm"
)

// Constants for the fixed-density heuristic (mirrors dsh estimate.ts).
const (
	// CharsPerToken is the heuristic text density.
	CharsPerToken = 4
	// BlockOverhead is the per-block JSON-framing overhead.
	BlockOverhead = 4
	// RoleOverhead is the per-message role-framing overhead.
	RoleOverhead = 4
)

// EstimateStructuralBlock returns a conservative structural-JSON price
// for blocks the typed arms don't recognize. Used for image
// references and any future merge-extended block kind whose request
// price is route-owned rather than fixed.
func EstimateStructuralBlock(block llm.ContentBlock) int {
	return BlockOverhead + ceilDiv(len(mustJSON(block)), CharsPerToken)
}

// EstimateContent prices content blocks recursively under the fixed
// density heuristic.
func EstimateContent(blocks []llm.ContentBlock) int {
	tokens := 0
	for _, b := range blocks {
		switch b.Type {
		case llm.BlockText, llm.BlockReasoning:
			tokens += ceilDiv(len(b.Text), CharsPerToken) + BlockOverhead
		case llm.BlockToolCall:
			tokens += ceilDiv(len(b.CallName), CharsPerToken) +
				ceilDiv(len(b.Arguments), CharsPerToken) +
				BlockOverhead
		case llm.BlockToolResult:
			tokens += EstimateContent(b.Content) + BlockOverhead
		default:
			tokens += EstimateStructuralBlock(b)
		}
	}
	return tokens
}

// EstimateMessage heuristically prices one model-visible message.
func EstimateMessage(msg llm.Message) int {
	return EstimateContent(msg.Content) + RoleOverhead
}

// EstimateSystemTokens prices the system-prompt part of one canonical
// request envelope. Returns 0 when system is empty.
func EstimateSystemTokens(system string) int {
	if system == "" {
		return 0
	}
	return ceilDiv(len(system), CharsPerToken) + RoleOverhead
}

// EstimateToolsTokens prices the tool-schema part of one canonical
// request envelope. Returns 0 when the list is empty.
func EstimateToolsTokens(tools []llm.ToolSchema) int {
	if len(tools) == 0 {
		return 0
	}
	return ceilDiv(len(mustJSON(tools)), CharsPerToken) + BlockOverhead
}

// EstimateHeader prices the complete non-surface request envelope
// (system + tools).
func EstimateHeader(system string, tools []llm.ToolSchema) int {
	return EstimateSystemTokens(system) + EstimateToolsTokens(tools)
}

// ceilDiv is integer division rounded up. Negative or zero divisor
// would be a bug; the function panics in that case.
func ceilDiv(num, den int) int {
	if den <= 0 {
		panic("tokenmeter: ceilDiv: non-positive denominator")
	}
	if num <= 0 {
		return 0
	}
	return (num + den - 1) / den
}

// mustJSON returns the canonical JSON encoding of v. Falls back to a
// 0-length string if marshaling fails — the resulting token count then
// defaults to BlockOverhead via ceilDiv.
func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}
