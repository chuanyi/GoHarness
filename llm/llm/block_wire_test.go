package llm

import (
	"encoding/json"
	"testing"
)

// TestContentBlock_ImageMarshalNested asserts that an image block
// emits the dsh wire shape `{type:"image", attachment:{...}}` (not
// the flat `{type:"image", attachmentId, mediaType, ...}` shape).
// The dsh browser's ui-attachment slot reads block.attachment.*; if
// the wire shape is flat, the slot falls back to "Attached content"
// text. See docs/migration.md §11.7.
func TestContentBlock_ImageMarshalNested(t *testing.T) {
	b := NewImageBlock(ImageAttachmentRef{
		AttachmentID: "cdb30873bdf16770bfea1fe86e44db7476e504c2dca1542b0660b20f47f523a7",
		MediaType:    "image/png",
		Bytes:        70,
		Width:        1024,
		Height:       768,
		Name:         "shot.png",
	})
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got["type"] != "image" {
		t.Errorf("type: want image, got %v", got["type"])
	}
	// Flat fields must NOT be at top level.
	for _, flatKey := range []string{"attachmentId", "mediaType", "bytes"} {
		if _, ok := got[flatKey]; ok {
			t.Errorf("flat key %q leaked to top level: %s", flatKey, string(raw))
		}
	}
	// All image fields must be inside the nested attachment object.
	att, ok := got["attachment"].(map[string]any)
	if !ok {
		t.Fatalf("attachment subobject missing: %s", string(raw))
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
	if att["width"].(float64) != 1024 {
		t.Errorf("attachment.width wrong: %v", att["width"])
	}
	if att["height"].(float64) != 768 {
		t.Errorf("attachment.height wrong: %v", att["height"])
	}
	if att["name"] != "shot.png" {
		t.Errorf("attachment.name wrong: %v", att["name"])
	}
}

// TestContentBlock_ImageUnmarshalNested asserts the dsh wire shape
// round-trips back into the same flat Go fields (encoder/decoder
// parity so the durable log + UI history both work).
func TestContentBlock_ImageUnmarshalNested(t *testing.T) {
	wire := `{"type":"image","attachment":{"attachmentId":"abc","mediaType":"image/png","bytes":42,"width":3,"height":4,"name":"a.png"}}`
	var b ContentBlock
	if err := json.Unmarshal([]byte(wire), &b); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if b.Type != BlockImage {
		t.Errorf("Type: want %q, got %q", BlockImage, b.Type)
	}
	if b.AttachmentID != "abc" || b.MediaType != "image/png" || b.Bytes != 42 || b.Width != 3 || b.Height != 4 || b.Name != "a.png" {
		t.Errorf("nested fields not parsed: %+v", b)
	}
}

// TestContentBlock_ImageUnmarshalFlat accepts the legacy flat shape
// the previous go-harness build wrote, so a one-shot migration is not
// required when this fix lands.
func TestContentBlock_ImageUnmarshalFlat(t *testing.T) {
	wire := `{"type":"image","attachmentId":"legacy","mediaType":"image/png","bytes":7,"width":1,"height":1}`
	var b ContentBlock
	if err := json.Unmarshal([]byte(wire), &b); err != nil {
		t.Fatalf("Unmarshal flat: %v", err)
	}
	if b.AttachmentID != "legacy" || b.Bytes != 7 {
		t.Errorf("flat fields not parsed: %+v", b)
	}
}

// TestContentBlock_TextMarshalUnchanged asserts non-image blocks
// keep the legacy flat shape — adding the image nesting must not
// perturb text/tool-call/tool-result wire bytes.
func TestContentBlock_TextMarshalUnchanged(t *testing.T) {
	b := NewTextBlock("hello world")
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	want := `{"type":"text","text":"hello world"}`
	if string(raw) != want {
		t.Errorf("text shape: want %s, got %s", want, string(raw))
	}
}
