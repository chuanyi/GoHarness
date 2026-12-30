package attachment

import (
	"context"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// FileAttachmentRef is one durable verbatim file (dsh FileAttachmentRef):
// the bytes are stored exactly as uploaded; AttachmentID is
// "sha256:<hex>" of those bytes; Name is the sanitized leaf name the
// stored copy is published under.
type FileAttachmentRef struct {
	AttachmentID string `json:"attachmentId"`
	Name         string `json:"name"`
	Bytes        int64  `json:"bytes"`
}

// FileStore is the verbatim-file half of the attachment service (dsh
// AttachmentStore.saveFileStream / saveFile + the local store's
// storedFilePath). LocalStore implements it; a Store without file
// support simply does not.
type FileStore interface {
	// SaveFile commits the bytes read from r verbatim under the
	// sanitized leaf name and returns the content-addressed ref.
	SaveFile(ctx context.Context, r io.Reader, name string) (FileAttachmentRef, error)
	// FilePath returns the read-only host path of a stored file, or
	// ErrNotFound when the ref is invalid or not stored.
	FilePath(ref FileAttachmentRef) (string, error)
}

// Files returns the mounted store's file half, or nil.
func Files(store Store) FileStore {
	fs, _ := store.(FileStore)
	return fs
}

// FileReceipts resolves a staged upload receipt (dsh
// fileUploads.resolve / retirePrompt) for prompt admission.
type FileReceipts interface {
	Resolve(sessionID, receiptID string) (FileAttachmentRef, bool)
	Retire(sessionID string, receiptIDs []string)
}

var (
	fileNameControl   = regexp.MustCompile("[\x00-\x1f\x7f]")
	fileNameReserved  = regexp.MustCompile(`[<>:"|?*]`)
	windowsDeviceName = regexp.MustCompile(`(?i)^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])$`)
)

// FileLeafName sanitizes a display name into the stored leaf name (dsh
// fileLeafName): last path segment, no control or reserved characters,
// no trailing dots / spaces, Windows device names escaped, at most 255
// UTF-8 bytes; empty and dot names become "file".
func FileLeafName(value string) string {
	if value == "" {
		return "file"
	}
	leaf := value[strings.LastIndexAny(value, `/\`)+1:]
	clean := fileNameControl.ReplaceAllString(leaf, "")
	clean = fileNameReserved.ReplaceAllString(clean, "_")
	clean = strings.TrimRight(strings.TrimSpace(clean), ". ")
	stem := clean
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	if windowsDeviceName.MatchString(strings.TrimRight(stem, ". ")) {
		clean = "_" + clean
	}
	if len(clean) > 255 {
		cut := 255
		for cut > 0 && !utf8.RuneStart(clean[cut]) {
			cut--
		}
		clean = clean[:cut]
	}
	clean = strings.TrimRight(clean, ". ")
	if clean == "" || clean == "." || clean == ".." {
		return "file"
	}
	return clean
}
