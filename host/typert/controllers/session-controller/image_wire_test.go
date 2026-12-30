package sessioncontroller

import (
	"encoding/json"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// TestSerializeEventForFollow_ImageNestedShape asserts that a
// user/message event whose ContentBlock has Type=BlockImage is emitted
// on the wire with the dsh nested `{type:"image", attachment:{...}}`
// shape (not the legacy flat shape that the dsh ui-attachment slot
// can't read). The fix is a typed round-trip in serializeEventForFollow;
// the previous code path used losslessjson.Marshal on a generic
// map[string]any (which can't dispatch MarshalJSON) and re-emitted the
// flat shape, so the browser fell back to "附加内容块".
func TestSerializeEventForFollow_ImageNestedShape(t *testing.T) {
	// build a user/message event with a text + image block
	msg := llm.NewMessage(llm.RoleUser, []llm.ContentBlock{
		llm.NewTextBlock("describe:"),
		llm.NewImageBlock(llm.ImageAttachmentRef{
			AttachmentID: "cdb30873bdf16770bfea1fe86e44db7476e504c2dca1542b0660b20f47f523a7",
			MediaType:    "image/png",
			Bytes:        70,
			Width:        1024,
			Height:       768,
			Name:         "shot.png",
		}),
	}, llm.Source{Kind: llm.SourceUser})
	// round-trip through Append so ev.Data is the losslessjson map
	// form (mimics what session.Append produces at runtime).
	store := session.NewStore(cordis.New())
	sess := store.Prepare("test", session.PrepareOptions{})
	ev := sess.Append("user/message", map[string]any{"message": msg})
	wire := serializeEventForFollow(ev)
	dataRaw, ok := wire["data"].(json.RawMessage)
	if !ok {
		t.Fatalf("data not a json.RawMessage: %T", wire["data"])
	}
	var payload struct {
		Message struct {
			Content []map[string]any `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(dataRaw, &payload); err != nil {
		t.Fatalf("Unmarshal wire data: %v\nraw: %s", err, string(dataRaw))
	}
	// Find the image block in the wire content
	var imageBlock map[string]any
	for _, b := range payload.Message.Content {
		if b["type"] == "image" {
			imageBlock = b
			break
		}
	}
	if imageBlock == nil {
		t.Fatalf("no image block in wire content: %s", string(dataRaw))
	}
	// The dsh shape: {type:"image", attachment:{...}}. Flat
	// fields must NOT be at the top level of the image block.
	for _, flatKey := range []string{"attachmentId", "mediaType", "bytes"} {
		if _, ok := imageBlock[flatKey]; ok {
			t.Errorf("flat key %q leaked to top level: %s", flatKey, string(dataRaw))
		}
	}
	att, ok := imageBlock["attachment"].(map[string]any)
	if !ok {
		t.Fatalf("attachment subobject missing on image block: %s", string(dataRaw))
	}
	if att["attachmentId"] != "cdb30873bdf16770bfea1fe86e44db7476e504c2dca1542b0660b20f47f523a7" {
		t.Errorf("attachment.attachmentId wrong: %v", att["attachmentId"])
	}
	if att["mediaType"] != "image/png" {
		t.Errorf("attachment.mediaType wrong: %v", att["mediaType"])
	}
	if att["bytes"].(float64) != 70 {
		t.Errorf("attachment.bytes wrong: %v", att["bytes"])
	}
	if att["name"] != "shot.png" {
		t.Errorf("attachment.name wrong: %v", att["name"])
	}
	if !strings.Contains(string(dataRaw), `"type":"image"`) {
		t.Errorf("type discriminator missing on wire: %s", string(dataRaw))
	}
	if !strings.Contains(string(dataRaw), `"attachment":{`) {
		t.Errorf("attachment subobject missing on wire: %s", string(dataRaw))
	}
}
