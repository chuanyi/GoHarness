// Package toolterminal is the model-facing PTY tool layer (dsh
// packages/terminal/tool-terminal).
//
// It registers six tools (terminal_open / terminal_send /
// terminal_read / terminal_signal / terminal_close / terminal_list)
// against core/tools.ToolRuntime and provides the system-prompt
// `tool:pty` guidance section. Background sends route through
// core/jobs (kind "pty-send"); foreground sends await readiness
// in-place.
//
// dsh parity: packages/terminal/tool-terminal/src/{index,render}.ts.
package toolterminal

// DefaultMaxResultBytes is the UTF-8 byte cap for one complete
// terminal acknowledgement (dsh index.ts:30).
const DefaultMaxResultBytes = 256 * 1024

// MinMaxResultBytes is the smallest cap that preserves every
// counter-backed PTY and job id in its creation acknowledgement
// (dsh index.ts:32).
const MinMaxResultBytes = 64

// JobKindPtySend is the jobs.JobKind used for background sends
// (dsh index.ts:21).
const JobKindPtySend = "pty-send"
