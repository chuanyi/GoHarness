package workflow

import (
	"errors"
	"fmt"
)

// WorkflowErrorCode is the machine-routable taxonomy of fatal workflow
// failures. dsh: packages/workflow/workflow/src/index.ts WorkflowErrorCode.
// Every code is fatal (consumers may exhaust).
type WorkflowErrorCode string

const (
	// ErrCodeScriptParse covers body parse failures (host-side parse
	// or worker compile). dsh: SCRIPT_PARSE.
	ErrCodeScriptParse WorkflowErrorCode = "SCRIPT_PARSE"
	// ErrCodeMetaInvalid covers meta validation failures
	// (missing name/description, malformed phases, etc.).
	// dsh: META_INVALID.
	ErrCodeMetaInvalid WorkflowErrorCode = "META_INVALID"
	// ErrCodeInvalidArgument covers bad agent/parallel/pipeline/phase/log
	// argument shapes (empty prompt, non-string title, etc.).
	// dsh: INVALID_ARGUMENT.
	ErrCodeInvalidArgument WorkflowErrorCode = "INVALID_ARGUMENT"
	// ErrCodeUnsupportedOption covers unknown or deferred agent() options
	// (effort, isolation, agentType). dsh: UNSUPPORTED_OPTION.
	ErrCodeUnsupportedOption WorkflowErrorCode = "UNSUPPORTED_OPTION"
	// ErrCodeUnsupportedSchema covers a schema outside the supported
	// JSON-Schema subset. dsh: UNSUPPORTED_SCHEMA.
	ErrCodeUnsupportedSchema WorkflowErrorCode = "UNSUPPORTED_SCHEMA"
	// ErrCodeAgentCap covers runaway-loop backstop (started >= maxTotalAgents).
	// dsh: AGENT_CAP.
	ErrCodeAgentCap WorkflowErrorCode = "AGENT_CAP"
	// ErrCodeItemCap covers parallel()/pipeline() item count over the cap.
	// dsh: ITEM_CAP.
	ErrCodeItemCap WorkflowErrorCode = "ITEM_CAP"
	// ErrCodeAgentStart covers host refusal to start a child (not a
	// cancellation race). dsh: AGENT_START.
	ErrCodeAgentStart WorkflowErrorCode = "AGENT_START"
	// ErrCodeAgentResult covers an infrastructure fault from a started
	// child (child-failed). dsh: AGENT_RESULT.
	ErrCodeAgentResult WorkflowErrorCode = "AGENT_RESULT"
	// ErrCodeResultUnserializable covers non-JSON return values from
	// the script. dsh: RESULT_UNSERIALIZABLE.
	ErrCodeResultUnserializable WorkflowErrorCode = "RESULT_UNSERIALIZABLE"
	// ErrCodeCancelled covers user-visible cancellation (caller cancel()
	// or input signal abort). dsh: CANCELED. (wire enum: CANCELED) //nolint:misspell
	ErrCodeCancelled WorkflowErrorCode = "CANCELLED" //nolint:misspell // wire enum
)

// AllCodes is the exhaustive list — every entry MUST appear here so
// plugin tests can assert set membership.
var AllCodes = []WorkflowErrorCode{
	ErrCodeScriptParse,
	ErrCodeMetaInvalid,
	ErrCodeInvalidArgument,
	ErrCodeUnsupportedOption,
	ErrCodeUnsupportedSchema,
	ErrCodeAgentCap,
	ErrCodeItemCap,
	ErrCodeAgentStart,
	ErrCodeAgentResult,
	ErrCodeResultUnserializable,
	ErrCodeCancelled,
}

// WorkflowError is the typed error for workflow-seam failures.
// dsh: packages/workflow/workflow/src/index.ts WorkflowError.
//
// Fatal drives the combinator discipline: parallel()/pipeline() re-throw
// a fatal error (a typoed option or a tripped cap must kill the script
// loudly), and reserve the per-item null for child-run failures and
// ordinary in-stage script errors.
//
// Every WorkflowErrorCode is fatal; the flag exists so the distinction
// is explicit at every catch site rather than implied.
type WorkflowError struct {
	Code  WorkflowErrorCode
	Msg   string
	Fatal bool
	Cause error
}

// NewWorkflowError builds a fatal WorkflowError (matches dsh default
// `this.fatal = options?.fatal ?? true`).
func NewWorkflowError(code WorkflowErrorCode, msg string) *WorkflowError {
	return &WorkflowError{Code: code, Msg: msg, Fatal: true}
}

// WrapWorkflowError builds a fatal WorkflowError wrapping a cause.
func WrapWorkflowError(code WorkflowErrorCode, msg string, cause error) *WorkflowError {
	return &WorkflowError{Code: code, Msg: msg, Fatal: true, Cause: cause}
}

// Error implements error.
func (e *WorkflowError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %s", e.Code, e.Msg, e.Cause.Error())
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Msg)
}

// Unwrap allows errors.Is/As to reach the cause.
func (e *WorkflowError) Unwrap() error { return e.Cause }

// IsFatalWorkflowError reports whether err is a WorkflowError with
// Fatal=true. The dsh equivalent uses `instanceof WorkflowError` — in
// goja the JS-side forgery barrier uses a marker field; the host-side
// Go function is the canonical check.
//
// A script-built error will never pass this check because:
//   - Go host errors are *WorkflowError; errors.As fails on plain errors.
//   - JS-thrown errors come back as Go errors via runtime translation,
//     and the runtime only converts host-side errors tagged with a
//     WorkflowErrorCode into *WorkflowError.
func IsFatalWorkflowError(err error) bool {
	if err == nil {
		return false
	}
	var we *WorkflowError
	return errors.As(err, &we) && we.Fatal
}
