package attachment

// ImageLimits mirrors dsh ImageAttachmentLimits
// (packages/attachment/attachment/src/types.ts:35). The values are
// consumed by admission to enforce batch / per-image / per-byte caps
// before any Put hits the durable store. The store seam also surfaces
// the limits as a session projection cell (session-controller
// projections.go) so the Web composer can show "max N images /
// max N bytes" hints before the user attaches.
//
// Defaults come from dsh attachment-local/src/index.ts:28-50. EXIF
// strip / sRGB / 2048×2048 normalization budget arrive in P2 — they
// require an image-decode pipeline that go-harness does not yet import.

const (
	// DefaultMaxImagesPerMessage is the cap on images inside one prompt.
	DefaultMaxImagesPerMessage = 20
	// DefaultMaxImageBytes is the per-image byte cap (20 MiB).
	DefaultMaxImageBytes = 20 * 1024 * 1024
	// DefaultMaxMessageImageBytes is the aggregate cap across one
	// prompt (200 MiB) — large enough for a multi-figure batch but
	// still small enough to keep a single request bounded.
	DefaultMaxMessageImageBytes = 200 * 1024 * 1024
	// DefaultMaxImagePixels is the per-image pixel budget (64 M).
	DefaultMaxImagePixels = 64_000_000
	// DefaultMaxImageDimension is the per-side dimension cap (8192 px).
	DefaultMaxImageDimension = 8192
)

// DefaultMediaTypes is the closed MIME allow-list (dsh
// attachment-local:177 hard-codes the same four types). Anything not in
// the set is rejected at admission.
var DefaultMediaTypes = []MIME{
	MimePNG,
	MimeJPEG,
	MimeWebP,
	MimeGIF,
}

// ImageLimits is the host-tunable batch / per-image configuration. Zero
// values fall back to the Default* constants; callers can pin tighter
// caps for specific routes.
type ImageLimits struct {
	MaxImagesPerMessage  int
	MaxImageBytes        int
	MaxMessageImageBytes int
	MaxImagePixels       int
	MaxImageDimension    int
	MediaTypes           []MIME
}

// DefaultImageLimits returns the dsh-parity defaults. Hosts that want a
// stricter cap should clone and edit a copy.
func DefaultImageLimits() ImageLimits {
	return ImageLimits{
		MaxImagesPerMessage:  DefaultMaxImagesPerMessage,
		MaxImageBytes:        DefaultMaxImageBytes,
		MaxMessageImageBytes: DefaultMaxMessageImageBytes,
		MaxImagePixels:       DefaultMaxImagePixels,
		MaxImageDimension:    DefaultMaxImageDimension,
		MediaTypes:           append([]MIME(nil), DefaultMediaTypes...),
	}
}

// allowedMedia reports whether mime is in the limits allow-list.
func (l ImageLimits) allowedMedia(mime MIME) bool {
	for _, m := range l.MediaTypes {
		if m == mime {
			return true
		}
	}
	return false
}

// admissionError is the wire-stable error type returned by
// AdmitPromptContent. The Code field matches dsh's
// ImageAdmissionErrorCode union (attachment/attachment/src/error.ts:3-26)
// — values NOT in that union would be rejected by the browser's zod
// decoder, so we mirror the exact strings rather than free-form errors.
type admissionError struct {
	Code    string
	Message string
}

func (e *admissionError) Error() string { return e.Message }

// admissionError codes (dsh ImageAdmissionErrorCode union, byte-for-byte).
const (
	admissionCodeTooManyImages      = "TOO_MANY_IMAGES"
	admissionCodeImagesTooLarge     = "IMAGES_TOO_LARGE"
	admissionCodeUnsupportedType    = "UNSUPPORTED_IMAGE_TYPE"
	admissionCodeInvalidImageBase64 = "INVALID_IMAGE_BASE64"
	admissionCodeImageTooLarge      = "IMAGE_TOO_LARGE"
	admissionCodeImageTooManyPixels = "IMAGE_TOO_MANY_PIXELS"
	admissionCodeImageDimTooLarge   = "IMAGE_DIMENSION_TOO_LARGE"
)
