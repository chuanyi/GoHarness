// Wire + behavior tests for attachment-local.
package attachmentlocal_test

import (
	"context"
	"encoding/base64"
	"path/filepath"
	"testing"

	"go-harness/core/attachment"
	attachmentlocal "go-harness/core/attachment-local"
)

// onePixelPNG is the smallest legal PNG (1x1 white) — used as a
// representative encoded payload so MIME-from-extension produces a
// meaningful answer.
const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

// mount builds a LocalStore over a fresh temp directory.
func mount(t *testing.T) *attachmentlocal.LocalStore {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "attachments", "v1")
	s, err := attachmentlocal.NewForTest(dir)
	if err != nil {
		t.Fatalf("NewForTest: %v", err)
	}
	return s
}

// TestPutResolveRoundTrip ensures Put + Resolve return the same
// reference and a usable host path.
func TestPutResolveRoundTrip(t *testing.T) {
	s := mount(t)
	ctx := context.Background()
	ref, err := s.Put(ctx, attachment.EncodedImageAttachment{
		MediaType: attachment.MimePNG,
		Data:      onePixelPNG,
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if ref.Kind != attachment.KindImage {
		t.Errorf("ref.Kind: want image, got %q", ref.Kind)
	}
	if len(ref.ID) != 64 { // sha256 hex
		t.Errorf("ref.ID length: want 64, got %d", len(ref.ID))
	}
	block, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if block.Attachment.AttachmentID != ref.ID {
		t.Errorf("Attachment.AttachmentID: want %q, got %q", ref.ID, block.Attachment.AttachmentID)
	}
	if block.Attachment.MediaType != attachment.MimePNG {
		t.Errorf("Mime:: %q %q", block.Attachment.MediaType, attachment.MimePNG)
	}
	if block.Type != "image" {
		t.Errorf("Type: want \"image\", got %q", block.Type)
	}
	if block.Attachment.AttachmentID == "" {
		t.Errorf("Attachment.AttachmentID is empty")
	}
}

// TestPutDedup ensures identical bytes dedupe to the same id.
func TestPutDedup(t *testing.T) {
	s := mount(t)
	ctx := context.Background()
	src := attachment.EncodedImageAttachment{MediaType: attachment.MimePNG, Data: onePixelPNG}
	a, err := s.Put(ctx, src)
	if err != nil {
		t.Fatalf("Put #1: %v", err)
	}
	b, err := s.Put(ctx, src)
	if err != nil {
		t.Fatalf("Put #2: %v", err)
	}
	if a.ID != b.ID {
		t.Errorf("identical bytes must dedupe: %q vs %q", a.ID, b.ID)
	}
}

// TestPutDifferentIDs ensures different bytes produce different ids.
func TestPutDifferentIDs(t *testing.T) {
	s := mount(t)
	ctx := context.Background()
	a, _ := s.Put(ctx, attachment.EncodedImageAttachment{MediaType: attachment.MimePNG, Data: onePixelPNG})
	other := base64.StdEncoding.EncodeToString([]byte("not-png-bytes"))
	b, _ := s.Put(ctx, attachment.EncodedImageAttachment{MediaType: attachment.MimePNG, Data: other})
	if a.ID == b.ID {
		t.Errorf("different bytes must produce different ids: %q", a.ID)
	}
}

// TestResolveUnknownID returns ErrNotFound.
func TestResolveUnknownID(t *testing.T) {
	s := mount(t)
	_, err := s.Resolve(context.Background(), attachment.AttachmentRef{Kind: attachment.KindImage, ID: "deadbeef"})
	if err != attachment.ErrNotFound {
		t.Errorf("want ErrNotFound, got %v", err)
	}
}

// TestList returns every put reference.
func TestList(t *testing.T) {
	s := mount(t)
	ctx := context.Background()
	ref, err := s.Put(ctx, attachment.EncodedImageAttachment{MediaType: attachment.MimePNG, Data: onePixelPNG})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	refs := s.List(ctx)
	if len(refs) != 1 {
		t.Fatalf("List: want 1, got %d", len(refs))
	}
	if refs[0].ID != ref.ID {
		t.Errorf("List[0].ID: want %q, got %q", ref.ID, refs[0].ID)
	}
}

// TestPutInvalidBase64 returns a decode error.
func TestPutInvalidBase64(t *testing.T) {
	s := mount(t)
	_, err := s.Put(context.Background(), attachment.EncodedImageAttachment{MediaType: attachment.MimePNG, Data: "###not-base64###"})
	if err == nil {
		t.Fatal("invalid base64 must fail")
	}
}

// TestPutUnsupportedKindIsRejected ensures Resolve refuses non-image
// kinds even if a forged id matches the layout.
func TestPutUnsupportedKindIsRejected(t *testing.T) {
	s := mount(t)
	_, err := s.Resolve(context.Background(), attachment.AttachmentRef{Kind: "video", ID: "deadbeef"})
	if err == nil {
		t.Fatal("unsupported kind must reject")
	}
}
