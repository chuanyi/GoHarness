// Package shell is the Go port of @deepseek-ai/dsh-shell + dsh-bash-local +
// dsh-tool-bash (Phase 2c consolidation): the abstract ShellExecutor (ctx
// service "shell"), a local implementation (cmd.exe on Windows, bash
// elsewhere), and the `bash` tool for model-requested command execution.
//
// Phase A/B extensions (docs/migration.md §3, §11.1): the original Phase 2c
// hard-coded `cmd.exe /C` on Windows and skipped env scrubbing, output
// spill, and graceful kill. This package was reorganized to mirror the dsh
// seams:
//
//	types.go      — Shell / Runtime / Result / CollectedOutput / RunOptions
//	env.go        — 4-layer env merge (scrubbed parent → overrides → caller → DSH_*)
//	output.go     — OutputCollector tail-keep + spill-to-temp
//	spill_acl_*.go— private temp-file permissions (0o600 / Windows DACL)
//	kill_*.go     — graceful SIGTERM→SIGKILL on POSIX, taskkill /T /F on Windows
//	detect.go     — ShellSpec + DetectAvailableShells + ResolveShell
//	runtime.go    — LocalRuntime (os/exec backed)
//	render.go     — model-facing markers (fixed order)
//	shell.go      — Plugin / RegisterBashTool
//	tool_pwsh.go  — Windows-only PowerShell tool
//	workdir.go    — workdir canonicalization
//
// Adaptations: the bash tool is gated through the approval hook
// (RequiresApproval) — the sandbox/policy layer that would confine commands
// arrives in a later phase (Phase C); until then the executor runs in the
// configured working directory with a timeout and the harness relies on the
// approval gate.
package shell

import (
	"context"
	"io"
	"time"
)

// ShellKind is the symbolic name of a well-known shell (used in config
// and detection results).
type ShellKind string

const (
	ShellCmd  ShellKind = "cmd"
	ShellBash ShellKind = "bash"
	ShellPwsh ShellKind = "pwsh"
	ShellSh   ShellKind = "sh"
)

// ShellSpec describes one selectable shell binary + argv template. The
// Argv method builds the full argv for running a user-supplied command
// through the shell:
//
//	[name, extras..., arg, command]
//
// dsh: bash-local uses `['bash', '-c', command]`; pwsh-local uses
// `['pwsh', '-NoProfile', '-NonInteractive', '-Command', command]`.
type ShellSpec struct {
	Kind   ShellKind
	Name   string   // program name (LookPath-resolvable or absolute)
	Arg    string   // single-flag argument preceding the command (e.g. "-c", "/C", "-Command")
	Extras []string // extra args between Name and Arg (e.g. ["-NoProfile", "-NonInteractive"])
}

// Argv returns the argv for running command through this shell.
func (s ShellSpec) Argv(command string) []string {
	argv := make([]string, 0, 2+len(s.Extras))
	argv = append(argv, s.Name)
	argv = append(argv, s.Extras...)
	argv = append(argv, s.Arg, command)
	return argv
}

// ShellExec bundles a Runtime with its configured shell and working
// directory (dsh ShellExecutor instance — one per (shell, cwd) pair so a
// per-session cwd override clones the bundle, not the runtime).
type ShellExec struct {
	Runtime Runtime
	Shell   ShellSpec
	Cwd     string
}

// Runtime executes a single argv under a shell, with timeout / env /
// output-capture semantics (dsh ShellExecutor).
type Runtime interface {
	// Run executes argv[0] as the program with argv[1:] as arguments.
	// The caller is responsible for prepending shell-specific args
	// (via ShellSpec.Argv) plus the user command string.
	Run(ctx context.Context, argv []string, opt RunOptions) (Result, error)
}

// RunOptions tunes one Runtime.Run call (dsh ShellExecSpec subset).
type RunOptions struct {
	// Timeout bounds the entire execution. Zero uses Runtime default.
	Timeout time.Duration
	// Grace is the SIGTERM→SIGKILL escalation window after timeout
	// (POSIX only — Windows uses taskkill /T /F directly). Zero uses
	// Runtime default.
	Grace time.Duration
	// Env is the caller's env, merged after scrubbed parent env and
	// DefaultEnvOverrides but before DshEnv.
	Env map[string]string
	// DshEnv holds trusted DSH_* entries (or any prefix the harness
	// blesses) — merged last, wins on conflict.
	DshEnv map[string]string
	// Stdin pipes to the child's stdin. nil = no stdin.
	Stdin io.Reader
	// NoDeadline arms no timeout at all (dsh onExpiry 'none'): the
	// caller's context and Process.Kill are the only ways to stop the
	// command. A caller that waits only for a while bounds its own wait.
	NoDeadline bool
	// Cwd overrides the runtime's working directory for this execution.
	Cwd string
}

// Result captures one completed execution (dsh ShellRunResult subset:
// exitCode / signal / timedOut / aborted / timeoutMs plus collected
// streams).
type Result struct {
	ExitCode  int
	Signal    string // non-empty iff killed by a named signal (POSIX)
	TimedOut  bool
	Aborted   bool
	TimeoutMs int64
	Stdout    CollectedOutput
	Stderr    CollectedOutput
	StartTime time.Time
	EndTime   time.Time
}

// CollectedOutput is one stream's bounded capture. When the stream
// exceeds the runtime's tail cap, the surplus spills to a private temp
// file. Text holds the last `maxBytes` bytes (head/tail-extracted if
// needed); SpillPath points at the full output on disk when truncated.
type CollectedOutput struct {
	Text      string
	Truncated bool   // tail-keep overflowed into spill
	SpillPath string // empty when no spill happened
}
