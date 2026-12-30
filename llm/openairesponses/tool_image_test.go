package openairesponses

import (
	"encoding/json"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

// TestToolResultOutputCarriesImages pins pi-ai convertToolResultOutput.
func TestToolResultOutputCarriesImages(t *testing.T) {
	history := []llm.Message{
		llm.NewToolResultMessage("c1", []llm.ContentBlock{
			llm.NewTextBlock("envelope"),
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "img1", MediaType: "image/png", Bytes: 3, Width: 1, Height: 1}),
		}, false),
	}
	resolve := func(string) ([]byte, string, error) { return []byte{1, 2, 3}, "image/png", nil }
	out, err := mapInput(history, "", resolve)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	s := string(raw)
	if !strings.Contains(s, `"type":"function_call_output"`) || !strings.Contains(s, `"image_url":"data:image/png;base64,AQID"`) || !strings.Contains(s, `"text":"envelope"`) {
		t.Fatalf("output = %s", s)
	}
}
