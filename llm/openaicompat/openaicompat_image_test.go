package openaicompat

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"go-harness/llm/llm"
)

// stubResolveImage returns the bytes + mime the test wants; matches
// the ResolveImage callback shape on llm.GenerateOptions.
func stubResolveImage(t *testing.T, want string, wantMime string) func(string) ([]byte, string, error) {
	t.Helper()
	return func(id string) ([]byte, string, error) {
		return []byte(want), wantMime, nil
	}
}

func TestMapMessages_PureTextIsStringContent(t *testing.T) {
	msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.NewTextBlock("hi")}}}
	wire, err := mapMessages(msgs, "", nil, true)
	if err != nil {
		t.Fatalf("mapMessages: %v", err)
	}
	if len(wire) != 1 {
		t.Fatalf("want 1 wire, got %d", len(wire))
	}
	if wire[0].Content != "hi" {
		t.Errorf("want Content=string(\"hi\"), got %T %v", wire[0].Content, wire[0].Content)
	}
}

func TestMapMessages_ImageEmitsDataURL(t *testing.T) {
	// 1x1 transparent PNG (smallest legal)
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="
	raw, _ := base64.StdEncoding.DecodeString(png)
	resolve := func(id string) ([]byte, string, error) { return raw, "image/png", nil }

	msgs := []llm.Message{{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.NewTextBlock("describe:"),
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "abc", MediaType: "image/png", Bytes: len(raw)}),
		},
	}}
	wire, err := mapMessages(msgs, "", resolve, true)
	if err != nil {
		t.Fatalf("mapMessages: %v", err)
	}
	if wire[0].Content == nil {
		t.Fatal("Content nil")
	}
	// Content should be a []map[string]any with text + image_url
	raw2, _ := json.Marshal(wire[0].Content)
	got := string(raw2)
	if want := "data:image/png;base64," + png; !contains(got, want) {
		t.Errorf("image_url data: URL missing: %s", got)
	}
	if !contains(got, `"type":"text"`) {
		t.Errorf("text part missing: %s", got)
	}
}

func TestMapMessages_ImageWithoutResolverRefused(t *testing.T) {
	msgs := []llm.Message{{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "abc", MediaType: "image/png"}),
		},
	}}
	_, err := mapMessages(msgs, "", nil, true)
	if err == nil {
		t.Fatal("expected error when image block has no resolver")
	}
}

func TestMapMessages_ResolverErrorPropagates(t *testing.T) {
	resolve := func(id string) ([]byte, string, error) {
		return nil, "", errFake
	}
	msgs := []llm.Message{{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "abc", MediaType: "image/png"}),
		},
	}}
	_, err := mapMessages(msgs, "", resolve, true)
	if err == nil {
		t.Fatal("expected error when resolver fails")
	}
}

var errFake = errFakeErr("nope")

type errFakeErr string

func (e errFakeErr) Error() string { return string(e) }

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
