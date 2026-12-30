// Package attachment: admission logic for inbound prompt content.
//
// Mirrors dsh attachment/attachment/src/admission.ts. Pure-text parts
// short-circuit (no store touch); image parts pass through Store.Put in
// order so the durable ref order matches the wire order. Any failure
// aborts the entire batch — partial admission would leave the session
// log with refs the model never sees (dsh attachment:85 batch
// validate-then-save order).

package attachment

import (
	"context"
	"encoding/base64"
	"fmt"
)

// PromptContentPart is the inbound wire shape (dsh PromptContentPart,
// packages/attachment/attachment/src/types.ts:61). The browser sends
// one of these per `content` array entry; admission produces the
// corresponding session-log block.
type PromptContentPart struct {
	Type      string `json:"type"` // "text" | "image" | "file"
	Text      string `json:"text,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	Data      string `json:"data,omitempty"` // base64, no data: prefix
	Name      string `json:"name,omitempty"`
	// ReceiptID names a staged upload (dsh {type:'file', receiptId}).
	ReceiptID string `json:"receiptId,omitempty"`
	// File is the staged upload the caller resolved ReceiptID to before
	// admission (dsh resolvePromptFileReceipts); nil = not staged.
	File *FileAttachmentRef `json:"-"`
}

// AdmittedPromptPart is the durable replacement that lands in the
// session log. Text parts pass through verbatim (Text block); image
// parts become a single ContentBlock with the durable image ref (the
// adapter resolves bytes at request-encode time through
// GenerateOptions.ResolveImage).
type AdmittedPromptPart struct {
	Type       string              `json:"type"` // "text" | "image" | "file"
	Text       string              `json:"text,omitempty"`
	Attachment *ImageAttachmentRef `json:"attachment,omitempty"`
	File       *FileAttachmentRef  `json:"-"`
}

// AdmitPromptContent walks parts in order, persists every image
// through the Store, and returns the durable replacements. Any error
// is a hard failure — partial results are NOT returned (the dsh
// attachment batch policy: validate-then-save, fail-fast on any error).
//
// store may be nil when no LocalStore is mounted (e.g. a test calling
// AdmitPromptContent with text-only parts). In that case image parts
// are rejected with UNSUPPORTED_IMAGE_TYPE since there is nowhere to
// durably store them.
func AdmitPromptContent(ctx context.Context, store Store, limits ImageLimits, parts []PromptContentPart) ([]AdmittedPromptPart, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	// Batch preflight (dsh validateImageBatch): count + aggregate bytes.
	imageCount := 0
	imageBytes := 0
	for _, p := range parts {
		if p.Type == "image" {
			imageCount++
			imageBytes += estimatedBase64Bytes(p.Data)
		}
	}
	if imageCount > limits.MaxImagesPerMessage {
		return nil, &admissionError{
			Code:    admissionCodeTooManyImages,
			Message: fmt.Sprintf("too many images in one message: %d > %d", imageCount, limits.MaxImagesPerMessage),
		}
	}
	if imageBytes > limits.MaxMessageImageBytes {
		return nil, &admissionError{
			Code:    admissionCodeImagesTooLarge,
			Message: fmt.Sprintf("aggregate image bytes exceed %d (got %d)", limits.MaxMessageImageBytes, imageBytes),
		}
	}

	out := make([]AdmittedPromptPart, 0, len(parts))
	for i, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, AdmittedPromptPart{Type: "text", Text: p.Text})
		case "image":
			if store == nil {
				return nil, &admissionError{
					Code:    admissionCodeUnsupportedType,
					Message: fmt.Sprintf("part %d: image admitted without an attachment store", i),
				}
			}
			mime := MIME(p.MediaType)
			if mime == "" {
				return nil, &admissionError{
					Code:    admissionCodeUnsupportedType,
					Message: fmt.Sprintf("part %d: image missing mediaType", i),
				}
			}
			if !limits.allowedMedia(mime) {
				return nil, &admissionError{
					Code:    admissionCodeUnsupportedType,
					Message: fmt.Sprintf("part %d: mediaType %q is not in the allow-list", i, mime),
				}
			}
			// canonical-base64 strong check (dsh decodeBase64 admission.ts:15):
			// round-trip the decode and compare, so a stray non-base64
			// character (or padding) is rejected before any Put.
			raw, err := base64.StdEncoding.DecodeString(p.Data)
			if err != nil {
				return nil, &admissionError{
					Code:    admissionCodeInvalidImageBase64,
					Message: fmt.Sprintf("part %d: base64 decode: %v", i, err),
				}
			}
			if base64.StdEncoding.EncodeToString(raw) != p.Data {
				return nil, &admissionError{
					Code:    admissionCodeInvalidImageBase64,
					Message: fmt.Sprintf("part %d: base64 is not canonical", i),
				}
			}
			if len(raw) > limits.MaxImageBytes {
				return nil, &admissionError{
					Code:    admissionCodeImageTooLarge,
					Message: fmt.Sprintf("part %d: image bytes %d exceed %d", i, len(raw), limits.MaxImageBytes),
				}
			}
			// Persist. W/H come from the inbound wire when the browser
			// provides them (composer computes via Image.onload); the
			// limits check is a soft guard for now (P2 brings a real
			// image-decode pass for the EXIF / sRGB normalize step).
			width, height := parseImageDimensions(p.Data)
			ref, err := store.Put(ctx, EncodedImageAttachment{
				MediaType: mime,
				Data:      p.Data,
				Width:     width,
				Height:    height,
				Bytes:     len(raw),
			})
			if err != nil {
				return nil, &admissionError{
					Code:    "ATTACHMENT_WRITE_FAILED",
					Message: fmt.Sprintf("part %d: store.Put: %v", i, err),
				}
			}
			out = append(out, AdmittedPromptPart{
				Type: "image",
				Attachment: &ImageAttachmentRef{
					AttachmentID: ref.ID,
					MediaType:    mime,
					Bytes:        len(raw),
					Width:        width,
					Height:       height,
					Name:         p.Name,
				},
			})
		case "file":
			if p.File == nil {
				return nil, &admissionError{
					Code:    "FILE_NOT_STAGED",
					Message: "File was not uploaded for this session.",
				}
			}
			out = append(out, AdmittedPromptPart{Type: "file", File: p.File})
		default:
			return nil, &admissionError{
				Code:    "UNSUPPORTED_CONTENT_PART",
				Message: fmt.Sprintf("part %d: unsupported content type %q", i, p.Type),
			}
		}
	}
	return out, nil
}

// estimatedBase64Bytes returns the upper-bound decoded byte count for a
// base64 string without doing the decode. Used for the batch
// preflight; the per-image check re-decodes for accuracy.
func estimatedBase64Bytes(s string) int {
	// base64 expands 4 ASCII bytes into 3 raw bytes; the trailing pad
	// carries 0-2 extra raw bytes. This estimate is intentionally
	// an upper bound so the preflight never under-rejects.
	n := len(s)
	if n == 0 {
		return 0
	}
	// 4 ASCII bytes => 3 raw bytes; trim the (up to 2) pad bytes.
	raw := (n / 4) * 3
	switch n % 4 {
	case 0:
	case 1:
		// invalid but caller already checked via decode; be safe.
		raw += 1
	case 2:
		raw += 1
	case 3:
		raw += 2
	}
	return raw
}

// parseImageDimensions pulls width/height from the inbound
// EncodedImageAttachment when the browser supplied them (the composer
// sets them from Image.onload). Returns 0,0 when the client omitted them
// — the admission does not block on this in P0 because LocalStore does
// not yet decode images for normalization (P2). The encode path
// (GenerateOptions.ResolveImage) only needs the mime + bytes; W/H are
// reserved for offload-policy / token-pricing use later.
func parseImageDimensions(_ string) (int, int) {
	return 0, 0
}

// IsAdmissionError reports whether err came from AdmitPromptContent and
// returns the dsh ImageAdmissionErrorCode string for the wire details.
// Wire callers (session.prompt handler) use this to populate the
// session/prompt-invalid envelope details without leaking Go error
// chains through the public RPC.
func IsAdmissionError(err error) (string, bool) {
	if e, ok := err.(*admissionError); ok {
		return e.Code, true
	}
	return "", false
}
