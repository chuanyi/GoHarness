// SessionQueryError + the closed SessionQueryErrorCode taxonomy
// (dsh SessionQueryError / SessionQueryErrorCode). Codes are wire-stable:
// string values are part of the cross-process contract and must not
// drift (CLAUDE.md §6 wire shape).

package sessionquerysqlite

import (
	"fmt"
)

// ErrorCode is one of the typed SESSION_QUERY_* failure codes. New codes
// are append-only; renaming or removing a code is a wire break.
type ErrorCode string

const (
	CodeAborted           ErrorCode = "SESSION_QUERY_ABORTED"
	CodeCorruptSession    ErrorCode = "SESSION_QUERY_CORRUPT_SESSION"
	CodeEventNotFound     ErrorCode = "SESSION_QUERY_EVENT_NOT_FOUND"
	CodeIndexFailed       ErrorCode = "SESSION_QUERY_INDEX_FAILED"
	CodeInvalidConfig     ErrorCode = "SESSION_QUERY_INVALID_CONFIG"
	CodeInvalidCursor     ErrorCode = "SESSION_QUERY_INVALID_CURSOR"
	CodeInvalidFilter     ErrorCode = "SESSION_QUERY_INVALID_FILTER"
	CodeInvalidLimit      ErrorCode = "SESSION_QUERY_INVALID_LIMIT"
	CodeInvalidQuery      ErrorCode = "SESSION_QUERY_INVALID_QUERY"
	CodeInvalidLineage    ErrorCode = "SESSION_QUERY_INVALID_LINEAGE"
	CodeInvalidSurface    ErrorCode = "SESSION_QUERY_INVALID_SURFACE"
	CodeInvalidWindow     ErrorCode = "SESSION_QUERY_INVALID_WINDOW"
	CodePersistenceFailed ErrorCode = "SESSION_QUERY_PERSISTENCE_FAILED"
	CodeSearchDisabled    ErrorCode = "SESSION_QUERY_SEARCH_DISABLED"
	CodeSessionNotFound   ErrorCode = "SESSION_QUERY_SESSION_NOT_FOUND"
	CodeStaleCursor       ErrorCode = "SESSION_QUERY_STALE_CURSOR"
	CodeSourceConflict    ErrorCode = "SESSION_QUERY_SOURCE_CONFLICT"
)

// SessionQueryError is the typed failure for all session-query methods.
type SessionQueryError struct {
	Code    ErrorCode
	Message string
	Cause   error
}

// Error implements the error interface.
func (e *SessionQueryError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap exposes Cause for errors.Is / errors.As.
func (e *SessionQueryError) Unwrap() error { return e.Cause }

// newError constructs a SessionQueryError with cause.
func newError(code ErrorCode, msg string, cause error) *SessionQueryError {
	return &SessionQueryError{Code: code, Message: msg, Cause: cause}
}

// indexClosedError returns the canonical "index is closed" error.
func indexClosedError() *SessionQueryError {
	return newError(CodeIndexFailed, "session-search SQLite index is closed", nil)
}
