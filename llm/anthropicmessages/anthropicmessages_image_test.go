package anthropicmessages

import (
	"encoding/base64"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

func TestBuildUserContentBlocks_ImageEmitsSourceBase64(t *testing.T) {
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
	wire, err := mapMessages(msgs, resolve, true)
	if err != nil {
		t.Fatalf("mapMessages: %v", err)
	}
	if len(wire) != 1 {
		t.Fatalf("want 1 wire, got %d", len(wire))
	}
	// Content should be a []map[string]any (Anthropic array form).
	parts, ok := wire[0]["content"].([]map[string]any)
	if !ok {
		t.Fatalf("content is %T, want []map[string]any", wire[0]["content"])
	}
	if len(parts) != 2 {
		t.Fatalf("want 2 parts, got %d", len(parts))
	}
	// Find the image part
	var img map[string]any
	for _, p := range parts {
		if p["type"] == "image" {
			img = p
		}
	}
	if img == nil {
		t.Fatal("no image part in wire content")
	}
	src, ok := img["source"].(map[string]any)
	if !ok {
		t.Fatalf("source is %T, want map[string]any", img["source"])
	}
	if src["type"] != "base64" {
		t.Errorf("source.type: want base64, got %v", src["type"])
	}
	if src["media_type"] != "image/png" {
		t.Errorf("source.media_type: want image/png, got %v", src["media_type"])
	}
	got, _ := src["data"].(string)
	if !strings.HasPrefix(got, png[:40]) {
		t.Errorf("source.data: prefix mismatch, got %.40s...", got)
	}
}

func TestBuildUserContentBlocks_ImageNoResolverRefused(t *testing.T) {
	msgs := []llm.Message{{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.NewImageBlock(llm.ImageAttachmentRef{AttachmentID: "abc", MediaType: "image/png"}),
		},
	}}
	_, err := mapMessages(msgs, nil, true)
	if err == nil {
		t.Fatal("expected error when image has no resolver")
	}
}
