// Canonical selection of a child's final assistant output (dsh
// dsh-subagent/assistant-output). Backend run results and
// subagent/end.lastAssistantMessage apply the same rule: select the last
// non-empty assistant message. An empty-content message records usage only
// when the loop appends it after a max-tokens step with no executable
// blocks, so it does not replace earlier output. If no non-empty message
// exists, select the accumulated assistant text. Selection is independent
// of the run's stop reason.
package subagent

import (
	"encoding/json"
	"strings"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// FinalAssistantOutput applies the selection rule to one complete
// child-owned event suffix (dsh finalAssistantOutput): the last non-empty
// assistant/message content, else the accumulated assistant/chunk
// text-delta stream, or nil when the child produced neither.
func FinalAssistantOutput(events []session.Event) []llm.ContentBlock {
	var message []llm.ContentBlock
	var partial []string
	for _, ev := range events {
		switch ev.Type {
		case "assistant/message":
			raw, err := losslessjson.Marshal(ev.Data)
			if err != nil {
				continue
			}
			var payload struct {
				Message llm.Message `json:"message"`
			}
			if json.Unmarshal(raw, &payload) != nil {
				continue
			}
			if len(payload.Message.Content) > 0 {
				message = payload.Message.Content
			}
		case "assistant/chunk":
			raw, err := losslessjson.Marshal(ev.Data)
			if err != nil {
				continue
			}
			var payload struct {
				Chunk struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"chunk"`
			}
			if json.Unmarshal(raw, &payload) != nil || payload.Chunk.Type != llm.ChunkTextDelta {
				continue
			}
			if payload.Chunk.Text != "" {
				partial = append(partial, payload.Chunk.Text)
			}
		}
	}
	if message != nil {
		return message
	}
	text := strings.Join(partial, "")
	if text == "" {
		return nil
	}
	return []llm.ContentBlock{llm.NewTextBlock(text)}
}
