// Package subprocess defines the abstract subprocess service seam
// (dsh @deepseek-ai/dsh-subprocess): executable lookup, fully-specified
// managed process trees with raw or collected stdio, tree-scoped
// termination, a shared environment scrub, and a terminal-process
// primitive.
//
// This is the Go port of the dsh subprocess seam. The local implementation
// lives in go-harness/host/subprocess/local (dsh
// @deepseek-ai/dsh-subprocess-local); other backends (PTY, remote, e2b)
// can implement this interface without changing consumers.
package subprocess

import (
	"context"
	"io"
	"os"
	"regexp"
	"runtime"
	"strings"
)

// ServiceName is the cordis service key (dsh ctx.subprocess).
const ServiceName = "subprocess"

// EnvPrefix is the trusted namespace for DSH_* environment variables
// (dsh DSH_ENV_PREFIX).
const EnvPrefix = "DSH_"

// sensitiveEnvPattern matches credential-shaped env names that must not
// leak into spawned children (dsh SENSITIVE_ENV_PATTERN).
var sensitiveEnvPattern = regexp.MustCompile(`(?i)(KEY|PASSWORD|SECRET|TOKEN)`)

// StdinMode is the stdin disposition (dsh SubprocessStdinMode).
type StdinMode int

const (
	// StdinIgnore leaves fd 0 on /dev/null.
	StdinIgnore StdinMode = iota
	// StdinPipe exposes stdin as an io.WriteCloser.
	StdinPipe
	// StdinData writes the bytes and closes immediately.
	StdinData
)

// StdinDisposition is the resolved stdin disposition.
type StdinDisposition struct {
	Mode StdinMode
	Data string
}

// OutputMode is the stdout/stderr disposition (dsh SubprocessOutputMode).
type OutputMode int

const (
	// OutputPipe exposes the raw stream for the caller's protocol decoding.
	OutputPipe OutputMode = iota
	// OutputInherit passes the parent's descriptor through.
	OutputInherit
	// OutputCollect buffers a bounded in-memory tail.
	OutputCollect
)

// CollectSpec is the bounded-collect shape (dsh SubprocessCollect).
type CollectSpec struct {
	MaxBytes      int
	SpillMaxBytes int // 0 disables spill entirely
}

// OutputDisposition resolves the output mode + collect spec.
type OutputDisposition struct {
	Mode    OutputMode
	Collect CollectSpec
}

// Stdio groups per-stream dispositions (dsh SubprocessStdio).
type Stdio struct {
	Stdin  StdinDisposition
	Stdout OutputDisposition
	Stderr OutputDisposition
}

// SpawnSpec is a fully-specified spawn request (dsh SubprocessSpawnSpec).
type SpawnSpec struct {
	Argv    []string
	Cwd     string
	Stdio   Stdio
	GraceMs int
	// Signal cancels the spawn / triggers termination escalation.
	Signal context.Context
	// Env is explicit caller env, layered on top of scrubbed parent env.
	Env map[string]string
}

// Outcome captures exit facts of one closed process (dsh SubprocessOutcome).
type Outcome struct {
	ExitCode *int
	Signal   string
}

// CollectedOutput captures one stream's bounded tail (dsh CollectedOutput).
type CollectedOutput struct {
	Text      string
	Truncated bool
	SpillPath string
}

// OutputRead is one incremental reader read (dsh SubprocessOutputRead).
type OutputRead struct {
	Text       string
	NextOffset int64
	Lossy      bool
	SpillPath  string
}

// OutputReader is the cursor-free incremental access to one collected
// stream (dsh SubprocessOutputReader).
type OutputReader interface {
	ReadFrom(fromByte int64) OutputRead
}

// CollectedOutputs is the per-handle collected reader bundle (dsh
// SubprocessCollectedOutputs).
type CollectedOutputs struct {
	Stdout OutputReader
	Stderr OutputReader
}

// Handle is one live child process rooted in its own process tree (dsh
// SubprocessHandle).
type Handle interface {
	PID() int
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Stderr() io.Reader
	Collected() CollectedOutputs
	Done() <-chan Outcome
	Terminate()
	WaitForExit(ctx context.Context) bool
}

// Runtime is the abstract subprocess service (dsh SubprocessRuntime).
// The terminal-process extension lives in terminal.go (SpawnTerminal).
type Runtime interface {
	// ResolveExecutable maps a bare PATH name or absolute path to a
	// canonical executable path (dsh resolveExecutable).
	ResolveExecutable(ctx context.Context, command string, env map[string]string) (string, error)
	// Spawn starts one managed child process.
	Spawn(spec SpawnSpec) (Handle, error)
	// SpawnTerminal allocates a real terminal and starts one owned
	// process session. Implementation lives in terminal.go.
	SpawnTerminal(spec TerminalSpawnSpec) (TerminalHandle, error)
}

// ScrubbedParentEnv returns the ambient parent environment minus
// credential-shaped names and minus all DSH_* names (dsh
// scrubbedParentEnv).
func ScrubbedParentEnv() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq < 0 {
			continue
		}
		k, v := kv[:eq], kv[eq+1:]
		if v == "" {
			continue
		}
		if sensitiveEnvPattern.MatchString(k) {
			continue
		}
		if hasEnvPrefix(k, EnvPrefix) {
			continue
		}
		out[k] = v
	}
	return out
}

// hasEnvPrefix reports whether name starts with prefix. Windows env names
// are case-insensitive (dsh contract); POSIX is case-sensitive.
func hasEnvPrefix(name, prefix string) bool {
	if len(name) < len(prefix) {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(name[:len(prefix)], prefix)
	}
	return name[:len(prefix)] == prefix
}
