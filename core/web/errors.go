// Package web is the Go port of @deepseek-ai/dsh-web: the web access
// capability seam (ctx service "web") that registers search/fetch providers
// and resolves them at execution time. The seam owns the selection rules
// and the maxResults cap; providers own the wire calls and credentials.
//
// dsh parity (packages/web/web/src/index.ts + types.ts):
//   - selection at call time (never at registration time)
//   - configured id missing → WEB_PROVIDER_CONFIGURED_MISSING
//   - configured id registered but unavailable → WEB_PROVIDER_CONFIGURED_UNAVAILABLE
//   - no id, exactly one usable → that provider
//   - no id, multiple usable → WEB_PROVIDER_AMBIGUOUS
//   - no usable provider → WEB_PROVIDER_UNAVAILABLE
//   - duplicate id → WEB_DUPLICATE_PROVIDER
//
// Go adaptations: providers accept context.Context instead of an AbortSignal
// (Go's idiomatic cancellation); the runtime guards its provider maps with a
// RWMutex so concurrent Search/Fetch calls from different agent sessions do
// not race with Register/Dispose.
package web

import (
	"errors"
	"fmt"
)

// Web error codes (dsh WebError.code). Open strings: consumers must tolerate
// provider-specific codes (e.g. transport layers may add their own). The
// local fetch provider additionally distinguishes invalid/blocked URLs,
// redirects, size/timeout caps, and unsupported content types.
const (
	// Provider-registry errors (seam-level).
	CodeDuplicateProvider             = "WEB_DUPLICATE_PROVIDER"
	CodeProviderConfiguredMissing     = "WEB_PROVIDER_CONFIGURED_MISSING"
	CodeProviderConfiguredUnavailable = "WEB_PROVIDER_CONFIGURED_UNAVAILABLE"
	CodeProviderAmbiguous             = "WEB_PROVIDER_AMBIGUOUS"
	CodeProviderUnavailable           = "WEB_PROVIDER_UNAVAILABLE"
	CodeProviderCredentialMissing     = "WEB_PROVIDER_CREDENTIAL_MISSING"
	// Provider-failure and cancellation errors (provider-level).
	CodeProviderError = "WEB_PROVIDER_ERROR"
	CodeAborted       = "WEB_ABORTED"
	// Local fetch provider policy errors.
	CodeInvalidURL             = "WEB_INVALID_URL"
	CodeBlockedURL             = "WEB_BLOCKED_URL"
	CodeUnsupportedContentType = "WEB_UNSUPPORTED_CONTENT_TYPE"
	CodeRedirectBlocked        = "WEB_REDIRECT_BLOCKED"
	CodeFetchTimeout           = "WEB_FETCH_TIMEOUT"
	CodeFetchTooLarge          = "WEB_FETCH_TOO_LARGE"
	// Local download provider policy errors.
	CodeDownloadTooLarge = "WEB_DOWNLOAD_TOO_LARGE"
	CodeDownloadAborted  = "WEB_DOWNLOAD_ABORTED"
	// Tool-layer download errors (path resolution).
	CodeInvalidFilePath = "WEB_INVALID_FILE_PATH"
)

// WebError is the typed web error (dsh WebError extends HarnessError).
// Go adaptation: the JS host detects the brand via `instanceof`, so the
// Go port pairs Error() with an Is(target) that matches on Code, and a
// Unwrap() that surfaces the underlying cause. Tool execution passes the
// error through unchanged; the structured `code` reaches the model via
// the tool result envelope.
type WebError struct {
	// Code is the machine-routable error code (one of the constants above,
	// or a provider-specific string).
	Code string
	// Message is the human-readable description; safe to render to the model.
	Message string
	// Cause is the underlying error preserved for diagnostics; never
	// required by callers (errors.Is still matches via the Code field).
	Cause error
}

// NewWebError builds a WebError; cause may be nil.
func NewWebError(code, message string, cause error) *WebError {
	return &WebError{Code: code, Message: message, Cause: cause}
}

// Error renders the message with a `[code]` prefix so log output is
// immediately classifiable. Matches the dsh error string shape: "<message>"
// with the code carried separately on the brand.
func (e *WebError) Error() string {
	if e == nil {
		return "<nil WebError>"
	}
	if e.Code == "" {
		return e.Message
	}
	return fmt.Sprintf("%s [%s]", e.Message, e.Code)
}

// Unwrap exposes the underlying cause for errors.Is/As walks; the cause
// chain itself is untouched so transitive errors.Is continues to work.
func (e *WebError) Unwrap() error { return e.Cause }

// Is reports whether target is a WebError with the same Code. This is
// the closest analog of the dsh instanceof brand check: the seam's
// selection logic and the tool execution pipeline match on code, not on
// the message string.
func (e *WebError) Is(target error) bool {
	var t *WebError
	if !errors.As(target, &t) {
		return false
	}
	if t == nil || t.Code == "" {
		return false
	}
	return e.Code == t.Code
}

// AsWebError unwraps to the deepest *WebError in the chain, mirroring
// errors.As semantics; returns (nil, false) if no WebError is found.
func AsWebError(err error) (*WebError, bool) {
	var w *WebError
	if !errors.As(err, &w) {
		return nil, false
	}
	return w, true
}
