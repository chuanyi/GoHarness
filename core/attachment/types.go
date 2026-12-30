// Package attachment is the Go port of @deepseek-ai/dsh-attachment:
// the durable image-attachment seam. A host package implements the
// Store service to persist + resolve content-addressed image
// attachments; consumers reference attachments by ID (an
// AttachmentRef) and never touch raw bytes directly. The Web composer
// and command handlers (when image admission is composed) hold
// references and resolve at request-encode time.
//
// Design notes (vs dsh):
//   - No normalization: go-harness stores source bytes verbatim
//     (sha256-dedup + atomic publish + fsync chain). EXIF stripping,
//     sRGB conversion, the 8-bit/2048x2048 budget, and the WebP/JPEG
//     quality ladder arrive in P2 — they require an image-decode
//     pipeline that go-harness does not yet import.
//   - No request projection: per-route transform caching lands in P2
//     once a route-specific image backend exists.
//   - References are a content hash (`sha256:<hex>`) plus an opaque
//     kind/mime pair: the seam does not commit to a fixed MIME
//     registry (PNG/JPEG/WebP are common; future formats fit).
package attachment

// PluginName is the cordis plugin name (dsh: 'attachment').
const PluginName = "attachment"

// ServiceName is the cordis service key (dsh ctx.attachments).
const ServiceName = "attachments"

// Kind is the discriminator inside AttachmentRef (dsh attachment kind).
type Kind string

const (
	KindImage Kind = "image"
)

// MIME is the wire media type carried on an attachment (dsh
// EncodedImageAttachment.mime).
type MIME string

const (
	MimePNG  MIME = "image/png"
	MimeJPEG MIME = "image/jpeg"
	MimeWebP MIME = "image/webp"
	MimeGIF  MIME = "image/gif"
)

// EncodedImageAttachment is the inbound wire payload: a base64
// string + mime + width/height + byte size. Matches dsh
// EncodedImageAttachment. The wire field name is `mediaType` (the
// dsh attachment wire schema, packages/attachment/attachment/src/
// types.ts:11) — earlier go-harness code used `mime` and silently
// rejected every browser upload because the decoder looked at the
// wrong key.
type EncodedImageAttachment struct {
	MediaType MIME   `json:"mediaType"`
	Data      string `json:"data"` // base64 (no data: URL prefix)
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Bytes     int    `json:"bytes,omitempty"`
}

// AttachmentRef names one persisted attachment. The Kind + ID pair is
// stable for the lifetime of the durable object.
type AttachmentRef struct {
	Kind Kind   `json:"kind"`
	ID   string `json:"id"` // sha256 hex digest; `<id>` prefix is the content hash
}

// ImageAttachmentRef is the durable image reference stored in the
// session event log (mirrors dsh ImageAttachmentRef at
// packages/attachment/attachment/src/types.ts:11). It carries the
// content-addressed attachmentId plus the metadata fields a model
// adapter needs to render handle-text without round-tripping to the
// store.
//
// Note: dsh stores THIS object as the entire `attachment` subobject of
// an image content block; an earlier go-harness draft put just the
// Kind+ID pair there, which the browser's ui-attachment decoder
// (web-frontend/packages/client/ui-attachment/src/client/loaders.ts)
// would silently drop (zod schema mismatch → empty image element).
type ImageAttachmentRef struct {
	AttachmentID       string `json:"attachmentId"` // sha256 hex
	MediaType          MIME   `json:"mediaType"`
	Bytes              int    `json:"bytes"`
	Width              int    `json:"width,omitempty"`
	Height             int    `json:"height,omitempty"`
	Name               string `json:"name,omitempty"`
	OriginalDimensions *struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"originalDimensions,omitempty"`
}

// ImageBlock is the wire shape handed to model-visible surfaces when
// an attachment is admitted into a request (dsh ImageBlock =
// {type:'image', attachment:ImageAttachmentRef}).
//
// Earlier go-harness code typed `Type` as AttachmentRef, which the JSON
// encoder serialized as `{"type":{"kind":"image","id":"…"}}` — a shape
// the browser decoders don't recognize. The field is a literal
// discriminator ("image"); the durable reference lives in `Attachment`.
type ImageBlock struct {
	Type       string              `json:"type"` // always "image"
	Attachment *ImageAttachmentRef `json:"attachment,omitempty"`
}
