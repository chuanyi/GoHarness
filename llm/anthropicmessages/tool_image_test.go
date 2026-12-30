package anthropicmessages

import (
	"encoding/json"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

// TestToolResultCarriesImageBlocks pins pi-ai anthropic convertContentBlocks:
// a tool result with images becomes a block array inside tool_result.
func TestToolResultCarriesImageBlocks(t *testing.T) {
	history := []llm.Message{
		llm.NewToolResultMessage("c1", []llm.ContentBlock{
			llm.NewTextBlock("envelope"),
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "img1", MediaType: "image/png", Bytes: 3, Width: 1, Height: 1}),
		}, false),
	}
	resolve := func(string) ([]byte, string, error) { return []byte{1, 2, 3}, "image/png", nil }
	out, err := mapMessages(history, resolve, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	s := string(raw)
	if !strings.Contains(s, `"type":"tool_result"`) || !strings.Contains(s, `"source":{"data":"AQID","media_type":"image/png","type":"base64"}`) || !strings.Contains(s, `"text":"envelope"`) {
		t.Fatalf("tool_result = %s", s)
	}
}
