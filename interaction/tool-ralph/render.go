package toolralph

import (
	"encoding/json"
	"fmt"
)

// truncationNotice is the suffix appended when the parent-facing
// result text is bounded. Byte-equivalent to dsh
// tool-ralph/src/index.ts:349.
const truncationNotice = "\n... [truncated]"

// boundResult caps text at maxChars, appending the truncation notice.
// Mirrors dsh tool-ralph/src/index.ts:352-356.
func boundResult(text string, maxChars int) string {
	if len(text) <= maxChars {
		return text
	}
	if maxChars <= len(truncationNotice) {
		return truncationNotice[:maxChars]
	}
	return text[:maxChars-len(truncationNotice)] + truncationNotice
}

// renderResult mirrors dsh tool-ralph/src/index.ts:359-374 —
// produces the model-facing text for a complete/blocked/budget-limited
// renderRoundFailure produces the model-facing error text for a
// round-failed terminal value. Mirrors dsh
// tool-ralph/src/index.ts:384-390.
func renderRoundFailure(t RalphTerminalResult, maxChars int) string {
	header := fmt.Sprintf("Ralph round %d child failed before producing a structured report.\n", t.RoundsStarted)
	if t.LastReport == nil {
		return boundResult(header+"No previous handoff was available.", maxChars)
	}
	repJSON, _ := json.MarshalIndent(t.LastReport, "", "  ")
	return boundResult(header+"Last successful handoff:\n"+string(repJSON), maxChars)
}
