package terminal

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// TerminalSessionID is the opaque identity minted by the registry for
// one live PTY session (dsh @deepseek-ai/dsh-terminal
// TerminalSessionIdValue branded type).
//
// The brand is enforced by convention: callers obtain one through
// TerminalSessionService.spawn (never by direct construction outside
// this package). Validation in NewTerminalSessionID enforces the
// non-empty + pty- prefix rule so a malformed string cannot escape
// the boundary.
type TerminalSessionID string

// NewTerminalSessionID validates a raw string into a TerminalSessionID.
// Used by tests and deserialization; production callers receive IDs
// from spawn.
func NewTerminalSessionID(raw string) (TerminalSessionID, error) {
	if raw == "" {
		return "", errors.New("terminal: sessionId must be non-empty")
	}
	if !strings.HasPrefix(raw, "pty-") {
		return "", fmt.Errorf("terminal: sessionId %q must start with \"pty-\"", raw)
	}
	return TerminalSessionID(raw), nil
}

// TerminalSignal is the POSIX/Windows signal vocabulary available
// to model-facing terminal_signal tool. Kept member-identical to
// host/subprocess.SubprocessTerminalSignal — change both together.
type TerminalSignal string

const (
	SignalSIGINT  TerminalSignal = "SIGINT"
	SignalSIGTERM TerminalSignal = "SIGTERM"
	SignalSIGKILL TerminalSignal = "SIGKILL"
	SignalSIGTSTP TerminalSignal = "SIGTSTP"
	SignalSIGHUP  TerminalSignal = "SIGHUP"
)

// AllSignals is the closed union (dsh tool-terminal schema enforces
// this exact set).
var AllSignals = []TerminalSignal{
	SignalSIGINT, SignalSIGTERM, SignalSIGKILL, SignalSIGTSTP, SignalSIGHUP,
}

// TerminalWaitReason is why one interactive send returned control to
// its caller (dsh packages/terminal/terminal/src/types.ts:29).
type TerminalWaitReason string

const (
	WaitReasonStdinRead    TerminalWaitReason = "stdin_read"
	WaitReasonInferredIdle TerminalWaitReason = "inferred_idle"
	WaitReasonTimeout      TerminalWaitReason = "timeout"
	WaitReasonSessionExit  TerminalWaitReason = "session_exit"
)

// TerminalSessionStatus is the top-level PTY process status, independent
// of any send's wait reason (dsh types.ts:39-41).
//
// JSON tags are load-bearing, not cosmetic: core/tool-terminal/plugin.go
// round-trips tool Execute() results through json.Marshal then
// losslessjson.MustUnmarshal (to satisfy the tools.ToolDefinition
// Execute/Render split — Render only sees the re-parsed
// losslessjson.Value, never the original Go struct), then its Render
// functions read this struct's fields back out of the resulting
// map[string]any by LOWERCASE key ("kind"/"exitCode"/"signal" — see
// terminal_send's and terminal_list's Render). Without tags,
// encoding/json emits the exported Go names verbatim ("Kind" with a
// capital K), so every one of those lookups silently missed (map
// access on an absent key, no panic) and Kind read back as "" forever
// — never "running" — regardless of the real session status. Found
// 2026-09-25: terminal_send always reported "[session: exited
// code=null signal=null]" for a demonstrably live, freshly-opened
// terminal (confirmed via a debug probe in
// core/terminal-pty-conpty/conpty.go: cmd.Wait() never returned,
// Terminate() was never called — the process was never actually dead).
type TerminalSessionStatus struct {
	Kind     string `json:"kind"` // "running" | "exited"
	ExitCode *int   `json:"exitCode"`
	Signal   string `json:"signal"` // nil for normal exit
}

// RunningStatus returns a running-status sentinel.
func RunningStatus() TerminalSessionStatus {
	return TerminalSessionStatus{Kind: "running"}
}

// ExitedStatus returns an exited-status with the given exit facts.
// exitCode and signal are mutually exclusive (one of them is set);
// both nil means "exited with unknown facts" (transport failure path).
func ExitedStatus(exitCode *int, signal string) TerminalSessionStatus {
	return TerminalSessionStatus{Kind: "exited", ExitCode: exitCode, Signal: signal}
}

// TerminalSpawnRequest is the request handed to the registry by
// terminal_open (dsh types.ts:44-51).
type TerminalSpawnRequest struct {
	// Type is the registered backend type (e.g. "shell").
	Type string
	// Name is an optional owner-local display name; must be unique per
	// owner if present.
	Name string
	// Cwd is the optional initial working directory. Backends interpret
	// it (typically fall back to the agent's session workspace root).
	Cwd string
}

// TerminalSpawnResult is the successful publication returned by spawn
// (dsh types.ts:174-177).
type TerminalSpawnResult struct {
	SessionID TerminalSessionID
	Name      string // empty when no name
	Type      string
	PID       *int // nil when backend has no top-level pid
	Status    TerminalSessionStatus
	Motd      string
}

// TerminalSessionSnapshot is the owner-visible summary of one
// published PTY session (dsh types.ts:134-144). Same shape as the
// spawn result minus motd.
type TerminalSessionSnapshot struct {
	SessionID TerminalSessionID
	Name      string
	Type      string
	PID       *int
	Status    TerminalSessionStatus
}

// TerminalReadRequest is the read parameters (dsh types.ts:104-109).
type TerminalReadRequest struct {
	// Offset is the newest-relative line offset. Defaults to 0.
	Offset int
	// Count is the requested line count. Defaults to 500; backend caps
	// still apply.
	Count int
}

// TerminalReadResult is the bounded scrollback page (dsh types.ts:112-123).
type TerminalReadResult struct {
	Text       string
	TotalLines int
	LineBegin  int // inclusive newest-relative offset of the first returned line
	LineEnd    int // exclusive newest-relative offset after the returned page
	Truncated  bool
}

// TerminalSendRequest is one line-oriented interactive request (dsh
// types.ts:65-71).
type TerminalSendRequest struct {
	Text   string
	Submit bool // true (default) writes Enter after text
	Signal context.Context
}

// TerminalSendRead is the incremental output consumed from one live
// send operation (dsh types.ts:73-79).
type TerminalSendRead struct {
	Delta     string
	Truncated bool
}

// TerminalSendResult is the settled result for one foreground or
// background send (dsh types.ts:82-91).
type TerminalSendResult struct {
	Viewport      string
	WaitReason    TerminalWaitReason
	SessionStatus TerminalSessionStatus
	Truncated     bool
}

// TerminalSendOperation is the live backend-owned send; exactly one
// may be active per PTY session (dsh types.ts:94-101).
type TerminalSendOperation interface {
	// Done resolves after readiness, timeout, cancellation, or
	// top-level process exit.
	Done() <-chan TerminalSendResult
	// ReadOutput consumes output produced since the previous call.
	ReadOutput() TerminalSendRead
	// Cancel requests SIGINT; returns false after the operation settled.
	Cancel() bool
	// Settled reports whether this operation has published its result
	// yet — dsh parity (session.ts checks `operation.settled`, a plain
	// boolean, directly). The registry's StartSend fencing (see its own
	// doc comment) used to peek Done() instead: fine for a caller who
	// abandoned the operation without ever reading Done(), but WRONG
	// once the legitimate caller (the tool layer) has already drained
	// the channel's one buffered value — a second peek then finds it
	// permanently empty-and-open and reports "still busy" forever, even
	// though the operation settled normally moments earlier. Found
	// 2026-09-25: every terminal_send after the first on a session
	// failed with SEND_ACTIVE despite each prior send having already
	// completed and been read by its own caller.
	Settled() bool
}

// TerminalSignalResult is the result of delivering a signal to a verified
// foreground process group (dsh types.ts:126-131).
type TerminalSignalResult struct {
	Delivered  bool // always true after success
	TargetPgid int  // process group that received the signal
}

// TerminalBackendSpawnSpec is the fully identified request handed
// from the registry to a backend (dsh types.ts:54-61).
type TerminalBackendSpawnSpec struct {
	SessionID TerminalSessionID
	OwnerID   string // agent.ID() string — dsh uses exact Agent reference
	Type      string
	Name      string // empty when no name
	Cwd       string // empty when backend should default
	Signal    context.Context
}

// TerminalBackendSession is the backend-owned live session retained
// by the registry (dsh types.ts:148-163). One per published session.
type TerminalBackendSession interface {
	Motd() string
	PID() *int

	StartSend(request TerminalSendRequest) TerminalSendOperation
	Read(request TerminalReadRequest) TerminalReadResult
	Signal(signal TerminalSignal) TerminalSignalResult
	Status() TerminalSessionStatus

	// Close idempotently terminates the captured owned process tree and
	// awaits quiescence.
	Close(reason string) error
}

// TerminalBackend is the replaceable provider for one PTY session
// type (dsh types.ts:166-171).
type TerminalBackend interface {
	Type() string
	// Spawn creates one unpublished session or rejects after cleaning
	// partial resources. Cleanup failures surface as
	// TerminalBackendCleanupError so the registry can roll back the
	// spawn without orphaning backend-owned resources.
	Spawn(spec TerminalBackendSpawnSpec) (TerminalBackendSession, error)
}

// TerminalBackendCleanupError wraps a backend-reported failure to
// clean partial resources after an unpublished setup failed (dsh
// types.ts:18-26).
type TerminalBackendCleanupError struct {
	SpawnError   error
	CleanupError error
}

func (e *TerminalBackendCleanupError) Error() string {
	return fmt.Sprintf("terminal: backend startup and cleanup both failed (spawn=%v, cleanup=%v)",
		e.SpawnError, e.CleanupError)
}

func (e *TerminalBackendCleanupError) Unwrap() error {
	if e.SpawnError != nil {
		return e.SpawnError
	}
	return e.CleanupError
}

// TerminalErrorCode is the closed union of machine-routable PTY service
// failures (dsh index.ts:55-63).
type TerminalErrorCode string

const (
	ErrCodeDuplicateBackend TerminalErrorCode = "DUPLICATE_BACKEND"
	ErrCodeDuplicateName    TerminalErrorCode = "DUPLICATE_NAME"
	ErrCodeForeignSession   TerminalErrorCode = "FOREIGN_SESSION"
	ErrCodeNoBackend        TerminalErrorCode = "NO_BACKEND"
	ErrCodeNoSession        TerminalErrorCode = "NO_SESSION"
	ErrCodeOwnerNotLive     TerminalErrorCode = "OWNER_NOT_LIVE"
	ErrCodeSendActive       TerminalErrorCode = "SEND_ACTIVE"
	ErrCodeServiceDisposing TerminalErrorCode = "SERVICE_DISPOSING"
)

// TerminalError carries a stable TerminalErrorCode (dsh index.ts:66-71).
type TerminalError struct {
	Code    TerminalErrorCode
	Message string
}

func (e *TerminalError) Error() string {
	return fmt.Sprintf("terminal[%s]: %s", e.Code, e.Message)
}

// NewTerminalError builds a TerminalError.
func NewTerminalError(code TerminalErrorCode, msg string) *TerminalError {
	return &TerminalError{Code: code, Message: msg}
}

// NewTerminalErrorf builds a TerminalError with a formatted message.
func NewTerminalErrorf(code TerminalErrorCode, format string, args ...any) *TerminalError {
	return &TerminalError{Code: code, Message: fmt.Sprintf(format, args...)}
}
