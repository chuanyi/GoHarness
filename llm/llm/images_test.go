package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func img(id string, bytes int) ContentBlock {
	return ContentBlock{Type: BlockImage, AttachmentID: id, MediaType: "image/png", Bytes: bytes, Width: 10, Height: 10}
}

// TestRequiredImageOffload: the count is the shortest oldest-first prefix of
// retained occurrences whose base64 length covers the excess; offloaded
// occurrences no longer count; an unbounded or fitting request needs none.
func TestRequiredImageOffload(t *testing.T) {
	msgs := []Message{
		NewUserMessage("a"),
		{Role: RoleUser, Content: []ContentBlock{img("sha256:a", 3000), img("sha256:b", 3000)}},
		{Role: RoleTool, Content: []ContentBlock{img("sha256:c", 3000)}},
	}
	// Each 3000-byte image is 4000 base64 bytes: 12000 total.
	if got := RequiredImageOffload(msgs, 12000); got != 0 {
		t.Fatalf("fitting request = %d, want 0", got)
	}
	if got := RequiredImageOffload(msgs, 7999); got != 2 {
		t.Fatalf("excess 4001 = %d, want 2 (one 4000-byte image is not enough)", got)
	}
	if got := RequiredImageOffload(msgs, 0); got != 0 {
		t.Fatalf("unbounded = %d, want 0", got)
	}
	msgs[1].Content[0].Offloaded = true
	if got := RequiredImageOffload(msgs, 7999); got != 1 {
		t.Fatalf("after one offload = %d, want 1", got)
	}
}

// TestProjectOffloadedImagesAndWire: offloaded occurrences become dsh
// placeholder text in the request; the durable block round-trips
// `offloaded` beside its attachment.
func TestProjectOffloadedImagesAndWire(t *testing.T) {
	b := img("sha256:abcdef", 100)
	b.Name = "shot.png"
	b.Offloaded = true
	msgs := []Message{{Role: RoleUser, Content: []ContentBlock{b, NewTextBlock("hi")}}}
	out := ProjectOffloadedImages(msgs, nil)
	if out[0].Content[0].Type != BlockText || !strings.HasPrefix(out[0].Content[0].Text, `[image omitted to fit request image limits; "shot.png" (sha256:abcdef).`) {
		t.Fatalf("placeholder = %+v", out[0].Content[0])
	}
	if msgs[0].Content[0].Type != BlockImage {
		t.Fatal("projection mutated the durable message")
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"offloaded":true`) {
		t.Fatalf("wire = %s, want offloaded", raw)
	}
	var back ContentBlock
	if err := json.Unmarshal(raw, &back); err != nil || !back.Offloaded || back.AttachmentID != "sha256:abcdef" {
		t.Fatalf("round trip = %+v, %v", back, err)
	}
	marked := OffloadOldestInRequest([]Message{{Role: RoleUser, Content: []ContentBlock{img("x", 1), img("y", 1)}}}, 1)
	if !marked[0].Content[0].Offloaded || marked[0].Content[1].Offloaded {
		t.Fatalf("request-local offload = %+v", marked[0].Content)
	}
}
