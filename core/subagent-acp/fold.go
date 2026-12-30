package subagentacp

import (
	"strings"
	"sync"

	"go-harness/llm/llm"
)

// assistantFold is the Go port of dsh AssistantOutputFold: ACP exposes no
// complete assistant messages, so the shared fold accumulates the child's
// agent_message_chunk text deltas and produces the final output at result
// settlement. dsh parity: a single mutex-protected strings.Builder.
//
// A zero value is ready to use. Collect is read-once; concurrent calls
// observe only the data accumulated before the first call.
type assistantFold struct {
	mu   sync.Mutex
	text strings.Builder
}

// pushText appends one text delta. dsh parity: ACP emits one delta per
// streamed chunk; non-text agent_message_chunk blocks contribute nothing.
func (f *assistantFold) pushText(delta string) {
	if delta == "" {
		return
	}
	f.mu.Lock()
	f.text.WriteString(delta)
	f.mu.Unlock()
}

// collect returns one text ContentBlock with the accumulated text, or nil
// when no text has been pushed yet. dsh parity: when the child produced
// neither a final assistant message nor any streamed text, the run
// returns an empty (nil) output.
func (f *assistantFold) collect() []llm.ContentBlock {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.text.Len() == 0 {
		return nil
	}
	return []llm.ContentBlock{{Type: llm.BlockText, Text: f.text.String()}}
}
