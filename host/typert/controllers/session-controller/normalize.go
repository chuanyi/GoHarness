package sessioncontroller

// Session-title helpers (dsh normalizeSessionTitle + safeSessionIdSegment
// aliases that lived in host/apiproxy/session-title.go). Normalization
// itself stays in core/session-title (one sanitizer, one byte budget,
// shared by user renames, fallback titles and provider titles).

import (
	"regexp"

	sessiontitle "go-harness/core/session-title"
)

// maxTitleBytes matches dsh's default session-title config (80).
const maxTitleBytes = sessiontitle.MaxTitleBytes

// normalizeSessionTitle sanitizes one accepted title and enforces the byte
// budget; may return "" after sanitization (dsh normalizeSessionTitle).
func normalizeSessionTitle(input string, maxBytes int) string {
	return sessiontitle.NormalizeTitle(input, maxBytes)
}

// safeSessionIDSegment sanitizes an id into one safe path segment (dsh
// safeSessionIdSegment).
func safeSessionIDSegment(id string) string {
	re := regexp.MustCompile(`[^A-Za-z0-9_-]`)
	return re.ReplaceAllString(id, "_")
}
