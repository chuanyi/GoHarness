// Wire + behavior tests for core/attachment admission.
package attachment_test

import (
	"context"
	"strings"
	"testing"

	"go-harness/core/attachment"
)

// mockStore is the test double for attachment.Store — captures Puts so
// tests can assert on durable-ref flow without hitting disk.
type mockStore struct {
	puts []attachment.EncodedImageAttachment
}

func (m *mockStore) Put(_ context.Context, src attachment.EncodedImageAttachment) (attachment.AttachmentRef, error) {
	m.puts = append(m.puts, src)
	return attachment.AttachmentRef{Kind: attachment.KindImage, ID: "deadbeef"}, nil
}

func (m *mockStore) Resolve(_ context.Context, _ attachment.AttachmentRef) (attachment.ImageBlock, error) {
	return attachment.ImageBlock{Type: "image"}, nil
}

func (m *mockStore) ReadBytes(_ context.Context, _ attachment.AttachmentRef) ([]byte, attachment.MIME, error) {
	return nil, "", nil
}

func (m *mockStore) List(_ context.Context) []attachment.AttachmentRef { return nil }

const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

func TestAdmitPromptContent_TextOnlyDoesNotTouchStore(t *testing.T) {
	store := &mockStore{}
	parts := []attachment.PromptContentPart{
		{Type: "text", Text: "hello"},
	}
	out, err := attachment.AdmitPromptContent(context.Background(), store, attachment.DefaultImageLimits(), parts)
	if err != nil {
		t.Fatalf("AdmitPromptContent: %v", err)
	}
	if len(out) != 1 || out[0].Type != "text" || out[0].Text != "hello" {
		t.Errorf("unexpected out: %+v", out)
	}
	if len(store.puts) != 0 {
		t.Errorf("text-only must not touch store, got %d puts", len(store.puts))
	}
}

func TestAdmitPromptContent_ImagePersists(t *testing.T) {
	store := &mockStore{}
	parts := []attachment.PromptContentPart{
		{Type: "text", Text: "describe "},
		{Type: "image", MediaType: "image/png", Data: onePixelPNG, Name: "shot.png"},
	}
	out, err := attachment.AdmitPromptContent(context.Background(), store, attachment.DefaultImageLimits(), parts)
	if err != nil {
		t.Fatalf("AdmitPromptContent: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("len(out): want 2, got %d", len(out))
	}
	if out[0].Type != "text" || out[1].Type != "image" {
		t.Errorf("out order broken: %+v", out)
	}
	if out[1].Attachment == nil || out[1].Attachment.AttachmentID != "deadbeef" {
		t.Errorf("image out missing ref: %+v", out[1].Attachment)
	}
	if out[1].Attachment.MediaType != "image/png" {
		t.Errorf("MediaType lost: %q", out[1].Attachment.MediaType)
	}
	if out[1].Attachment.Name != "shot.png" {
		t.Errorf("Name lost: %q", out[1].Attachment.Name)
	}
	if len(store.puts) != 1 {
		t.Errorf("want 1 put, got %d", len(store.puts))
	}
}

func TestAdmitPromptContent_UnsupportedTypeRejected(t *testing.T) {
	store := &mockStore{}
	parts := []attachment.PromptContentPart{
		{Type: "image", MediaType: "image/svg+xml", Data: onePixelPNG},
	}
	_, err := attachment.AdmitPromptContent(context.Background(), store, attachment.DefaultImageLimits(), parts)
	if err == nil {
		t.Fatal("unsupported mediaType must fail")
	}
	code, ok := attachment.IsAdmissionError(err)
	if !ok || code != "UNSUPPORTED_IMAGE_TYPE" {
		t.Errorf("want UNSUPPORTED_IMAGE_TYPE, got %v / %v", code, err)
	}
}

func TestAdmitPromptContent_InvalidBase64Rejected(t *testing.T) {
	store := &mockStore{}
	parts := []attachment.PromptContentPart{
		{Type: "image", MediaType: "image/png", Data: "###not-base64###"},
	}
	_, err := attachment.AdmitPromptContent(context.Background(), store, attachment.DefaultImageLimits(), parts)
	if err == nil {
		t.Fatal("invalid base64 must fail")
	}
	code, _ := attachment.IsAdmissionError(err)
	if code != "INVALID_IMAGE_BASE64" {
		t.Errorf("want INVALID_IMAGE_BASE64, got %v", code)
	}
}

func TestAdmitPromptContent_NonCanonicalBase64Rejected(t *testing.T) {
	// OnePixelPNG is canonical; a prefix-padded variant that decodes
	// to the same bytes but does NOT round-trip-encode identically
	// should fail the canonical-base64 check (dsh decodeBase64
	// admission.ts:15).
	store := &mockStore{}
	parts := []attachment.PromptContentPart{
		{Type: "image", MediaType: "image/png", Data: " " + onePixelPNG},
	}
	_, err := attachment.AdmitPromptContent(context.Background(), store, attachment.DefaultImageLimits(), parts)
	if err == nil {
		t.Fatal("non-canonical base64 must fail")
	}
}

func TestAdmitPromptContent_TooManyImagesRejected(t *testing.T) {
	store := &mockStore{}
	limits := attachment.DefaultImageLimits()
	limits.MaxImagesPerMessage = 2
	parts := []attachment.PromptContentPart{
		{Type: "image", MediaType: "image/png", Data: onePixelPNG},
		{Type: "image", MediaType: "image/png", Data: onePixelPNG},
		{Type: "image", MediaType: "image/png", Data: onePixelPNG},
	}
	_, err := attachment.AdmitPromptContent(context.Background(), store, limits, parts)
	if err == nil {
		t.Fatal("too-many-images must fail")
	}
	code, _ := attachment.IsAdmissionError(err)
	if code != "TOO_MANY_IMAGES" {
		t.Errorf("want TOO_MANY_IMAGES, got %v", code)
	}
}

func TestAdmitPromptContent_UnknownPartTypeRejected(t *testing.T) {
	store := &mockStore{}
	parts := []attachment.PromptContentPart{
		{Type: "audio", Data: "x"},
	}
	_, err := attachment.AdmitPromptContent(context.Background(), store, attachment.DefaultImageLimits(), parts)
	if err == nil {
		t.Fatal("unknown type must fail")
	}
	if !strings.Contains(err.Error(), "unsupported content type") {
		t.Errorf("unexpected error: %v", err)
	}
}
