package shell

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// LocalRuntime runs commands in-process via os/exec with timeout,
// graceful kill, env merge, and output spill. Mirrors dsh
// packages/shell/bash-local/src/index.ts LocalBashExecutor +
// packages/subprocess/subprocess-local/src/spawn.ts.
type LocalRuntime struct {
	Cwd            string
	DefaultTimeout time.Duration
	DefaultGrace   time.Duration
	MaxOutputBytes int
	MaxSpillBytes  int64
	ScrubPatterns  []string
	EnvOverrides   map[string]string
	Logger         *slog.Logger

	// Decode converts raw subprocess-output bytes into a Text string
	// at OutputCollector.Finalize time. nil = bytes-as-UTF-8 (the
	// historical behavior; safe on POSIX). Set automatically on
	// Windows by NewLocalRuntime via ConsoleDecodeFunc so that bash
	// → Windows PE builtin output (`where.exe`, `taskkill.exe`,
	// etc.) is rescued from OEM-codepage mojibake.
	Decode func([]byte) string

	// Live, when set, supplies the user-editable budgets per execution
	// (dsh LocalBashExecutor volatile Config): a settings write applies
	// to the next command without a restart. Zero fields fall back to
	// the static fields above.
	Live func() LiveConfig
}

// LiveConfig is the live, user-editable part of the executor config
// (dsh bash-local Config: cwd / timeoutMs / maxTimeoutMs /
// maxOutputBytes / maxSpillBytes / graceMs).
type LiveConfig struct {
	Cwd            string
	TimeoutMs      int64
	MaxTimeoutMs   int64
	MaxOutputBytes int
	MaxSpillBytes  int64
	GraceMs        int64
}

// NewLocalRuntime builds a runtime with sensible defaults.
func NewLocalRuntime(cwd string, logger *slog.Logger) *LocalRuntime {
	return &LocalRuntime{
		Cwd:            cwd,
		DefaultTimeout: 30 * time.Second,
		DefaultGrace:   3 * time.Second,
		MaxOutputBytes: 64 * 1024,
		MaxSpillBytes:  64 * 1024 * 1024,
		ScrubPatterns:  DefaultScrubPatterns,
		EnvOverrides:   DefaultEnvOverrides,
		Decode:         ConsoleDecodeFunc(),
		Logger:         logger,
	}
}

// Effective returns the budgets the next execution uses: the live
// values where set, otherwise the static fields.
func (r *LocalRuntime) Effective() LiveConfig {
	eff := LiveConfig{
		Cwd:            r.Cwd,
		TimeoutMs:      r.DefaultTimeout.Milliseconds(),
		MaxTimeoutMs:   DefaultMaxTimeoutMs,
		MaxOutputBytes: r.MaxOutputBytes,
		MaxSpillBytes:  r.MaxSpillBytes,
		GraceMs:        r.DefaultGrace.Milliseconds(),
	}
	if r.Live == nil {
		return eff
	}
	live := r.Live()
	if live.Cwd != "" {
		eff.Cwd = live.Cwd
	}
	if live.TimeoutMs > 0 {
		eff.TimeoutMs = live.TimeoutMs
	}
	if live.MaxTimeoutMs > 0 {
		eff.MaxTimeoutMs = live.MaxTimeoutMs
	}
	if live.MaxOutputBytes > 0 {
		eff.MaxOutputBytes = live.MaxOutputBytes
	}
	if live.MaxSpillBytes > 0 {
		eff.MaxSpillBytes = live.MaxSpillBytes
	}
	if live.GraceMs > 0 {
		eff.GraceMs = live.GraceMs
	}
	return eff
}

// DefaultMaxTimeoutMs caps per-call timeout overrides (dsh bash-local
// maxTimeoutMs default).
const DefaultMaxTimeoutMs int64 = 600_000

// ResolveTimeout applies the executor's default and cap to a per-call
// request (dsh clampTimeout): <= 0 uses the default; larger values are
// clamped to the cap.
func (r *LocalRuntime) ResolveTimeout(requestMs int64) time.Duration {
	eff := r.Effective()
	ms := requestMs
	if ms <= 0 {
		ms = eff.TimeoutMs
	}
	if eff.MaxTimeoutMs > 0 && ms > eff.MaxTimeoutMs {
		ms = eff.MaxTimeoutMs
	}
	return time.Duration(ms) * time.Millisecond
}

// ProcessStatus is the lifecycle of a started process (dsh
// ShellProcessStatus).
type ProcessStatus string

const (
	ProcessRunning   ProcessStatus = "running"
	ProcessCompleted ProcessStatus = "completed"
	ProcessKilled    ProcessStatus = "killed"
)

// Process is a live handle over one started command (dsh
// ShellExecution): Done closes when it settles; Result is the
// foreground projection; Stdout/Stderr are non-consuming offset readers
// for background observers; Kill terminates the process tree.
type Process struct {
	cmd    *exec.Cmd
	grace  time.Duration
	stdout *OutputCollector
	stderr *OutputCollector
	logger *slog.Logger

	done chan struct{}

	mu       sync.Mutex
	status   ProcessStatus
	killed   bool
	timedOut bool
	aborted  bool
	result   Result
	err      error
}

// Done closes when the process has exited and its streams are final.
func (p *Process) Done() <-chan struct{} { return p.done }

// Status reports the lifecycle state.
func (p *Process) Status() ProcessStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

// Result blocks until the process settles and returns the foreground
// projection. The error is non-nil only for a wait failure that is not
// an exit status (dsh result() rejects only for infrastructure
// failures); timeouts, aborts and kills resolve with a descriptive
// Result.
func (p *Process) Result() (Result, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.result, p.err
}

// Stdout is the non-consuming reader over captured stdout.
func (p *Process) Stdout() *OutputCollector { return p.stdout }

// Stderr is the non-consuming reader over captured stderr.
func (p *Process) Stderr() *OutputCollector { return p.stderr }

// Kill terminates the process tree. Returns false when the process had
// already finished; idempotent.
func (p *Process) Kill() bool {
	return p.stop(func() { p.killed = true })
}

func (p *Process) stop(mark func()) bool {
	p.mu.Lock()
	if p.status != ProcessRunning {
		p.mu.Unlock()
		return false
	}
	already := p.killed || p.timedOut || p.aborted
	mark()
	p.mu.Unlock()
	if already {
		return true
	}
	if err := killTree(p.cmd, p.grace); err != nil && p.logger != nil {
		p.logger.Warn("shell: kill tree failed", "error", err)
	}
	return true
}

// Start spawns argv and returns its live handle (dsh
// ShellExecutor.execute). opt.Timeout > 0 arms the deadline kill
// (classified TimedOut); opt.NoDeadline arms none (dsh onExpiry
// 'none'). Canceling ctx kills the process (classified Aborted).
func (r *LocalRuntime) Start(ctx context.Context, argv []string, opt RunOptions) (*Process, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("shell: empty argv")
	}
	eff := r.Effective()
	timeout := opt.Timeout
	if timeout <= 0 && !opt.NoDeadline {
		timeout = time.Duration(eff.TimeoutMs) * time.Millisecond
	}
	grace := opt.Grace
	if grace <= 0 {
		grace = time.Duration(eff.GraceMs) * time.Millisecond
	}
	cwd := opt.Cwd
	if cwd == "" {
		cwd = eff.Cwd
	}

	env := MergeEnv(os.Environ(), r.EnvOverrides, opt.Env, opt.DshEnv,
		r.ScrubPatterns, runtime.GOOS == "windows")

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = env
	if opt.Stdin != nil {
		cmd.Stdin = opt.Stdin
	}
	setProcessGroup(cmd) // POSIX: Setpgid for process-group kill; Windows: no-op

	p := &Process{
		cmd:    cmd,
		grace:  grace,
		stdout: NewOutputCollectorWithDec(eff.MaxOutputBytes, eff.MaxSpillBytes, r.Decode, r.Logger),
		stderr: NewOutputCollectorWithDec(eff.MaxOutputBytes, eff.MaxSpillBytes, r.Decode, r.Logger),
		logger: r.Logger,
		done:   make(chan struct{}),
		status: ProcessRunning,
	}
	cmd.Stdout = p.stdout
	cmd.Stderr = p.stderr

	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("shell: start: %w", err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	go func() {
		var timer <-chan time.Time
		if timeout > 0 && !opt.NoDeadline {
			t := time.NewTimer(timeout)
			defer t.Stop()
			timer = t.C
		}
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		var waitErr error
		select {
		case waitErr = <-exited:
		case <-timer:
			p.stop(func() { p.timedOut = true })
			waitErr = <-exited
		case <-ctxDone:
			p.stop(func() { p.aborted = true })
			waitErr = <-exited
		}
		p.settle(start, timeout, waitErr)
	}()
	return p, nil
}

// settle records the terminal state exactly once and closes Done.
func (p *Process) settle(start time.Time, timeout time.Duration, waitErr error) {
	res := Result{
		StartTime: start,
		EndTime:   time.Now(),
		TimeoutMs: timeout.Milliseconds(),
		Stdout:    p.stdout.Finalize(),
		Stderr:    p.stderr.Finalize(),
	}
	p.mu.Lock()
	res.TimedOut = p.timedOut
	res.Aborted = p.aborted
	var ee *exec.ExitError
	switch {
	case waitErr == nil:
		res.ExitCode = 0
	case errors.As(waitErr, &ee):
		res.ExitCode = ee.ExitCode()
		if runtime.GOOS != "windows" {
			if status, ok := ee.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				res.Signal = status.Signal().String()
			}
		}
	default:
		p.err = fmt.Errorf("shell: %w", waitErr)
	}
	p.result = res
	if p.killed || p.timedOut || p.aborted {
		p.status = ProcessKilled
	} else {
		p.status = ProcessCompleted
	}
	p.mu.Unlock()
	close(p.done)
}

// Run executes argv under the runtime's configured shell semantics
// and waits for it (the foreground projection of Start). The caller
// (typically the bash tool) is responsible for prepending
// shell-specific args (via ShellSpec.Argv) plus the user command. A
// deadline kill returns the Result alongside a "timed out" error for
// callers that branch on it.
func (r *LocalRuntime) Run(ctx context.Context, argv []string, opt RunOptions) (Result, error) {
	p, err := r.Start(ctx, argv, opt)
	if err != nil {
		return Result{}, err
	}
	res, err := p.Result()
	if err != nil {
		return res, err
	}
	if res.TimedOut {
		return res, fmt.Errorf("shell: command timed out after %dms", res.TimeoutMs)
	}
	return res, nil
}
