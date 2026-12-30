package openaicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

func toolImageHistory() []llm.Message {
	return []llm.Message{
		llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock("look")}, llm.Source{Kind: llm.SourceUser}),
		llm.NewToolResultMessage("c1", []llm.ContentBlock{
			llm.NewTextBlock("<path>a.png</path>"),
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "img1", MediaType: "image/png", Bytes: 3, Width: 1, Height: 1}),
		}, false),
	}
}

func fakeResolve(id string) ([]byte, string, error) { return []byte{1, 2, 3}, "image/png", nil }

// TestToolResultImagesFollowAsUserMessage pins pi-ai openai-completions:
// the tool message keeps the text and the images follow in one user
// message (chat tool messages cannot carry images). Before, the image was
// dropped and read_image never reached the model.
func TestToolResultImagesFollowAsUserMessage(t *testing.T) {
	msgs, err := mapMessages(toolImageHistory(), "", fakeResolve, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(msgs)
	s := string(raw)
	if !strings.Contains(s, `"role":"tool"`) || !strings.Contains(s, "a.png") || !strings.Contains(s, `"tool_call_id":"c1"`) {
		t.Fatalf("tool message: %s", s)
	}
	if !strings.Contains(s, `"text":"Attached image(s) from tool result:"`) || !strings.Contains(s, `"url":"data:image/png;base64,AQID"`) {
		t.Fatalf("image follow-up missing: %s", s)
	}
	// Without a resolver the image is not transmitted.
	msgs, err = mapMessages(toolImageHistory(), "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(msgs)
	if strings.Contains(string(raw), "Attached image") {
		t.Fatalf("image sent without resolver: %s", raw)
	}
}
