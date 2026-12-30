package llm

import (
	"errors"
	"regexp"
)

// Stable provider-neutral machine-routing codes. The string values are the
// dsh LlmError codes verbatim: llm-retry's retryableCodes and the browser
// (ui-chat quota notice routes on 'QUOTA') match on them.
const (
	CodeAuth                  = "AUTH"
	CodeRateLimit             = "RATE_LIMIT"
	CodeNoAdapter             = "NO_ADAPTER"
	CodeInvalidCatalog        = "INVALID_CATALOG"
	CodeMissingCredential     = "MISSING_CREDENTIAL"
	CodeQuotaExceeded         = "QUOTA" // dsh QUOTA_EXCEEDED_CODE
	CodeContextWindowExceeded = "CONTEXT_WINDOW_EXCEEDED"
	CodeInvalidRequest        = "INVALID_REQUEST"
	CodeNetwork               = "TRANSPORT" // dsh: request never got a response
	CodeServer                = "SERVER"    // dsh: provider 5xx / overloaded
	CodeTimeout               = "TIMEOUT"
	CodeEmptyResponse         = "EMPTY_RESPONSE" // dsh EMPTY_RESPONSE_CODE
	// CodeProvider is a provider failure with no finer classification
	// (in-band stream errors, unexpected non-2xx statuses).
	CodeProvider = "PROVIDER"
)

// LlmError is the harness error type for model calls (dsh LlmError extends
// HarnessError).
type LlmError struct {
	Failure LlmFailure
}

func (e *LlmError) Error() string { return e.Failure.Message }

// AsLlmError extracts an LlmError from err, if any.
func AsLlmError(err error) (*LlmError, bool) {
	var le *LlmError
	if errors.As(err, &le) {
		return le, true
	}
	return nil, false
}

// NewLlmError builds an LlmError from message/code.
func NewLlmError(code, message string) *LlmError {
	return &LlmError{Failure: LlmFailure{Code: code, Message: message}}
}

// ErrorForStatus classifies a non-2xx provider response (dsh llm-deepseek
// providerError): auth / quota / rate-limit by status, then the body
// wording. A 400 is CONTEXT_WINDOW_EXCEEDED only when the provider text
// says the context overflowed (dsh isContextWindowExceededError); any other
// rejected request is INVALID_REQUEST — e.g. a malformed message order is
// not something compaction can fix.
func ErrorForStatus(status int, body string) string {
	switch {
	case status == 401 || status == 403:
		return CodeAuth
	case status == 402 || IsQuotaExceededError(body):
		return CodeQuotaExceeded
	case status == 429:
		return CodeRateLimit
	case IsContextWindowExceededError(body):
		return CodeContextWindowExceeded
	case status == 400 || status == 413:
		return CodeInvalidRequest
	case status >= 500:
		return CodeServer
	default:
		return CodeProvider
	}
}

// Context-overflow wording (dsh error.ts STRUCTURED_CONTEXT_OVERFLOW,
// TOO_LARGE_FOR_CONTEXT, EXCEEDS_MODEL_CONTEXT and the two inline phrases).
var contextOverflowRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:^|[^a-z0-9])context[\s_-](?:length|window)[\s_-](?:exceed(?:ed|s)?|overflow(?:ed)?|limit[\s_-]exceeded)(?:$|[^a-z0-9])`),
	regexp.MustCompile(`(?i)\b(?:maximum|max)(?:\s+(?:allowed|supported))?\s+context\s+(?:length|window)\b`),
	regexp.MustCompile(`(?i)\b(?:request|prompt|input|messages?)\s+(?:is\s+|are\s+)?too\s+(?:large|long)\s+for\s+(?:(?:this|the)\s+)?(?:model(?:'s)?\s+)?context(?:\s+window)?\b`),
	regexp.MustCompile(`(?i)\b(?:input|prompt|request)\s+(?:is\s+)?too\s+(?:long|large)\s+for\s+(?:this|the)\s+model\b`),
	regexp.MustCompile(`(?i)\b(?:input|prompt|request|messages?)\b.{0,40}\b(?:exceed(?:s|ed)?|overflows?|is\s+larger\s+than)\b.{0,40}\b(?:the\s+)?(?:model(?:'s)?\s+)?context(?:\s+(?:length|window))?\b`),
}

// Exhausted-quota wording (dsh error.ts isQuotaExceededError).
var quotaRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\binsufficient[\s_-]+(?:quota|balance|credits?)\b`),
	regexp.MustCompile(`(?i)\b(?:quota|usage[\s_-]+limit)[\s_-]+(?:exceeded|exhausted|reached)\b`),
	regexp.MustCompile(`(?i)\bexceed(?:ed|s)?[\s_-]+(?:(?:your|the)[\s_-]+)?(?:current[\s_-]+)?quota\b`),
	regexp.MustCompile(`(?i)\b(?:balance|credits?)[\s_-]+(?:exhausted|depleted)\b`),
	regexp.MustCompile(`(?i)\bout[\s_-]+of[\s_-]+(?:credits?|budget)\b`),
}

// IsContextWindowExceededError reports whether provider error text names
// a request exceeding the model context window.
func IsContextWindowExceededError(detail string) bool { return matchAny(contextOverflowRes, detail) }

// IsQuotaExceededError reports terminal quota / balance exhaustion (not a
// transient rate limit).
func IsQuotaExceededError(detail string) bool { return matchAny(quotaRes, detail) }

func matchAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}
