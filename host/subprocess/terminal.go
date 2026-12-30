package subprocess

import (
	"context"
	"io"
)

// TerminalSignalName is the closed union of signals that the
// terminal-process primitive can deliver. Kept member-identical to
// terminal.TerminalSignal — change both together.
type TerminalSignalName string

const (
	SignalSIGINT  TerminalSignalName = "SIGINT"
	SignalSIGTERM TerminalSignalName = "SIGTERM"
	SignalSIGKILL TerminalSignalName = "SIGKILL"
	SignalSIGTSTP TerminalSignalName = "SIGTSTP"
	SignalSIGHUP  TerminalSignalName = "SIGHUP"
)

// TerminalSpawnSpec is the fully specified terminal-process spawn
// (dsh packages/subprocess/subprocess/src/types.ts:213-233).
type TerminalSpawnSpec struct {
	Argv []string
	Cwd  string
	Env  map[string]string
	Rows int
	Cols int
	// TerminalType is the value advertised via TERM (e.g. "dumb").
	TerminalType string
	// GraceMs is the SIGTERM-to-SIGKILL escalation window for
	// teardown.
	GraceMs int
	// Signal cancels allocation; a published handle owns its
	// lifetime after spawn returns.
	Signal context.Context
}

// TerminalForeground is the foreground process-group state (dsh types.ts:236-241).
type TerminalForeground struct {
	ProcessGroupId int
	InputWaiting   bool
}

// TerminalActivity is the lifecycle observation returned by InspectActivity.
type TerminalActivity struct {
	State    string // "idle" | "busy" | "unknown"
	Revision int64
}

// TerminalHandle is the live terminal session (dsh types.ts:257-297).
// The local implementation uses ConPTY (Windows) or forkpty (POSIX).
type TerminalHandle interface {
	PID() int
	Output() io.Reader
	Done() <-chan Outcome
	Write(data string) error
	Resize(cols, rows int) error
	InspectForeground() (TerminalForeground, error)
	InspectActivity() TerminalActivity
	SignalForeground(signal TerminalSignalName) (int, error)
	Terminate() error
}
