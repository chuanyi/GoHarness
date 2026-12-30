package attachment

import (
	"context"
	"errors"
)

// SaveImageInput is one image committed from bytes the host already holds
// (dsh AttachmentStore.saveImage input): the read_image tool's file bytes.
type SaveImageInput struct {
	Data      []byte
	MediaType MIME
	Name      string
}

// ImageSaver is the optional store capability that validates, normalizes
// and durably commits image bytes (dsh AttachmentStore.saveImage +
// imageLimits). A store without it cannot back read_image.
type ImageSaver interface {
	SaveImage(ctx context.Context, in SaveImageInput) (ImageAttachmentRef, error)
	ImageLimits() ImageLimits
}

// Images returns the store's ImageSaver face, or nil.
func Images(store Store) ImageSaver {
	if s, ok := store.(ImageSaver); ok {
		return s
	}
	return nil
}

// AttachmentError codes (dsh AttachmentErrorCode subset used by saveImage).
const (
	CodeInvalidImage           = "INVALID_IMAGE"
	CodeImageTypeMismatch      = "IMAGE_TYPE_MISMATCH"
	CodeImageTooLarge          = "IMAGE_TOO_LARGE"
	CodeImageDimensionTooLarge = "IMAGE_DIMENSION_TOO_LARGE"
	CodeImageTooManyPixels     = "IMAGE_TOO_MANY_PIXELS"
	CodeUnsupportedImageType   = "UNSUPPORTED_IMAGE_TYPE"
	CodeAttachmentWriteFailed  = "ATTACHMENT_WRITE_FAILED"
)

// AttachmentError is a coded store refusal (dsh AttachmentError).
type AttachmentError struct {
	Code    string
	Message string
	Cause   error
}

func (e *AttachmentError) Error() string { return e.Message }
func (e *AttachmentError) Unwrap() error { return e.Cause }

// NewAttachmentError builds a coded error.
func NewAttachmentError(code, message string, cause error) *AttachmentError {
	return &AttachmentError{Code: code, Message: message, Cause: cause}
}

// AttachmentErrorCode returns the code of a coded error, or "".
func AttachmentErrorCode(err error) string {
	var ae *AttachmentError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}
