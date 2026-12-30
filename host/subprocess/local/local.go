// Package local implements the subprocess seam for the local host
// (dsh @deepseek-ai/dsh-subprocess-local): detached process trees with
// Node-shaped per-stream stdio, credential-scrubbed environment, and
// tree-scoped SIGTERM→grace→SIGKILL escalation. POSIX kills the process
// group; Windows uses taskkill /T /F.
package local

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/host/subprocess"
)

var _ = runtime.GOOS // keep runtime import

// PluginName is the cordis plugin name (dsh: 'subprocess-local').
const PluginName = "subprocess-local"

// Runtime is the local subprocess service extended with the
// terminal-process primitive (PTY session). SpawnTerminal dispatches
// to the platform-specific PTY backend in pty_other.go / pty_windows.go.
type Runtime struct {
	mu   sync.Mutex
	live map[*handle]struct{}
}

// NewRuntime builds a Runtime bound to ctx.
func NewRuntime(ctx *cordis.Context) *Runtime {
	rt := &Runtime{live: map[*handle]struct{}{}}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error {
			rt.disposeAll()
			return nil
		}, nil
	})
	return rt
}

// Plugin is the registered Plugin.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, _ any) error {
			rt := NewRuntime(ctx)
			if _, err := ctx.Provide(subprocess.ServiceName, rt, nil); err != nil {
				return err
			}
			return nil
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// ResolveExecutable maps a bare PATH name or absolute path to a canonical
// executable path (dsh resolveExecutable).
func (r *Runtime) ResolveExecutable(_ context.Context, command string, env map[string]string) (string, error) {
	if command == "" {
		return "", fmt.Errorf("subprocess-local: executable must be non-empty")
	}
	if !filepath.IsAbs(command) && (strings.ContainsRune(command, '/') || (runtime.GOOS == "windows" && strings.ContainsRune(command, '\\'))) {
		return "", fmt.Errorf("subprocess-local: command %q is a relative path; use an absolute path or a bare PATH name", command)
	}
	merged := mergeEnv(subprocess.ScrubbedParentEnv(), env)
	if filepath.IsAbs(command) {
		info, err := os.Stat(command)
		if err != nil {
			return "", fmt.Errorf("subprocess-local: command %q is not an executable file", command)
		}
		if info.IsDir() {
			return "", fmt.Errorf("subprocess-local: command %q is not an executable file", command)
		}
		return command, nil
	}
	// Walk PATH (with PATHEXT on Windows). The first extension is "" so a
	// command that already names its extension ("cmd.exe") matches the
	// dir/cmd.exe candidate without spurious tries (dir/cmd.exe.COM, etc.).
	path := merged["PATH"]
	if path == "" {
		path = os.Getenv("PATH")
	}
	extensions := []string{""}
	if runtime.GOOS == "windows" {
		ext := merged["PATHEXT"]
		if ext == "" {
			ext = os.Getenv("PATHEXT")
		}
		if ext == "" {
			ext = ".COM;.EXE;.BAT;.CMD"
		}
		for _, e := range strings.Split(ext, ";") {
			if e == "" {
				continue
			}
			extensions = append(extensions, e)
		}
	}
	for _, dir := range filepath.SplitList(path) {
		for _, ext := range extensions {
			candidate := filepath.Join(dir, command+ext)
			info, err := os.Stat(candidate)
			if err != nil {
				continue
			}
			if info.IsDir() {
				continue
			}
			return candidate, nil
		}
	}
	return "", fmt.Errorf("subprocess-local: command %q was not found on PATH", command)
}

// Spawn starts one managed child process.
func (r *Runtime) Spawn(spec subprocess.SpawnSpec) (subprocess.Handle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("subprocess-local: argv must contain a program")
	}
	h := &handle{
		rt:        r,
		argv:      append([]string(nil), spec.Argv...),
		cwd:       spec.Cwd,
		env:       mergeEnv(subprocess.ScrubbedParentEnv(), spec.Env),
		graceMs:   spec.GraceMs,
		stdoutCh:  make(chan *subprocess.Outcome, 1),
		stdoutRdr: newTailReader(),
		stderrRdr: newTailReader(),
		stdinCh:   make(chan io.WriteCloser, 1),
		collected: subprocess.CollectedOutputs{},
	}
	// Build the *exec.Cmd.
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Cwd
	cmd.Env = envSlice(h.env)
	// Configure stdio per spec.
	h.applyStdio(cmd, spec.Stdio)
	// Detach into its own process group (POSIX) / job (Windows) so the
	// escalation can kill the whole tree, not just the leader.
	h.detachCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("subprocess-local: spawn %q: %w", spec.Argv[0], err)
	}
	h.cmd = cmd
	h.pid = cmd.Process.Pid
	r.mu.Lock()
	r.live[h] = struct{}{}
	r.mu.Unlock()
	// Pump collected output into tail readers (for OutputCollect streams).
	go h.pumpCollected()
	// Wire abort signal → terminate.
	if spec.Signal != nil {
		go func() {
			<-spec.Signal.Done()
			h.Terminate()
		}()
	}
	// Watch process exit.
	go h.wait()
	return h, nil
}

// handle is the local implementation of subprocess.Handle.
type handle struct {
	rt        *Runtime
	cmd       *exec.Cmd
	pid       int
	argv      []string
	cwd       string
	env       map[string]string
	graceMs   int
	stdinCh   chan io.WriteCloser
	stdoutCh  chan *subprocess.Outcome
	stdoutRdr *tailReader
	stderrRdr *tailReader
	stdinW    io.WriteCloser
	stdoutR   io.Reader
	stderrR   io.Reader
	collected subprocess.CollectedOutputs

	doneOnce   sync.Once
	done       chan subprocess.Outcome
	termOnce   sync.Once
	terminated atomic.Bool
}

// applyStdio wires the per-stream stdio dispositions.
func (h *handle) applyStdio(cmd *exec.Cmd, stdio subprocess.Stdio) {
	switch stdio.Stdin.Mode {
	case subprocess.StdinIgnore:
		cmd.Stdin = nil
	case subprocess.StdinPipe, subprocess.StdinData:
		// Both pipe; Data writes bytes + closes after Start.
		stdinR, stdinW := io.Pipe()
		cmd.Stdin = stdinR
		h.stdinW = stdinW
		go func() {
			if stdio.Stdin.Mode == subprocess.StdinData && stdio.Stdin.Data != "" {
				_, _ = stdinW.Write([]byte(stdio.Stdin.Data))
			}
			// Leave the writer open for StdinPipe; close for StdinData.
			if stdio.Stdin.Mode == subprocess.StdinData {
				_ = stdinW.Close()
			}
		}()
	}
	switch stdio.Stdout.Mode {
	case subprocess.OutputPipe:
		out, err := cmd.StdoutPipe()
		if err == nil {
			h.stdoutR = out
		}
	case subprocess.OutputInherit:
		cmd.Stdout = os.Stdout
	case subprocess.OutputCollect:
		buf := &bytes.Buffer{}
		cmd.Stdout = buf
		h.stdoutRdr.buf = buf
		h.collected.Stdout = h.stdoutRdr
	}
	switch stdio.Stderr.Mode {
	case subprocess.OutputPipe:
		out, err := cmd.StderrPipe()
		if err == nil {
			h.stderrR = out
		}
	case subprocess.OutputInherit:
		cmd.Stderr = os.Stderr
	case subprocess.OutputCollect:
		buf := &bytes.Buffer{}
		cmd.Stderr = buf
		h.stderrRdr.buf = buf
		h.collected.Stderr = h.stderrRdr
	}
}

// detachCmd sets SysProcAttr to detach the child into its own process
// group / job so tree-scoped kill works.
func (h *handle) detachCmd(cmd *exec.Cmd) {
	// Process-platform specific setup is provided by detach_other.go /
	// detach_windows.go.
	configureSysProcAttr(cmd)
}

// pumpCollected is a placeholder; collected-output tail readers are
// driven by the bytes.Buffer that backs the output spec (OutputCollect).
func (h *handle) pumpCollected() {}

// wait blocks until the process exits and emits the outcome.
func (h *handle) wait() {
	err := h.cmd.Wait()
	h.doneOnce.Do(func() {
		out := subprocess.Outcome{}
		// Status extraction is platform-specific: Windows returns a
		// different shape than POSIX, so we route through platform code.
		out = extractOutcome(err, out)
		ch := h.doneCh()
		ch <- out
		close(ch)
	})
	h.rt.mu.Lock()
	delete(h.rt.live, h)
	h.rt.mu.Unlock()
}

func (h *handle) doneCh() chan subprocess.Outcome {
	if h.done == nil {
		h.done = make(chan subprocess.Outcome, 1)
	}
	return h.done
}

// PID returns the process id.
func (h *handle) PID() int { return h.pid }

// Stdin returns the writer when StdinPipe.
func (h *handle) Stdin() io.WriteCloser { return h.stdinW }

// Stdout returns the raw stdout when OutputPipe.
func (h *handle) Stdout() io.Reader { return h.stdoutR }

// Stderr returns the raw stderr when OutputPipe.
func (h *handle) Stderr() io.Reader { return h.stderrR }

// Collected returns the per-stream collected readers.
func (h *handle) Collected() subprocess.CollectedOutputs { return h.collected }

// Done returns a channel closed when the process exits with its outcome.
func (h *handle) Done() <-chan subprocess.Outcome { return h.doneCh() }

// Terminate begins the SIGTERM→grace→SIGKILL escalation (dsh
// SubprocessHandle.terminate).
func (h *handle) Terminate() {
	h.termOnce.Do(func() {
		h.terminated.Store(true)
		go h.escalate()
	})
}

// WaitForExit observes whole-tree liveness (dsh
// SubprocessHandle.waitForExit).
func (h *handle) WaitForExit(ctx context.Context) bool {
	select {
	case <-h.doneCh():
		return true
	case <-ctx.Done():
		return false
	}
}

// escalate kills the process tree with SIGTERM, waits graceMs, then
// SIGKILL (or taskkill /T /F on Windows). The platform-specific
// implementation lives in escalate_other.go / escalate_windows.go.
func (h *handle) escalate() {
	if h.cmd == nil || h.cmd.Process == nil {
		return
	}
	escalateOnPlatform(h)
}

// disposeAll terminates every still-live handle and awaits settlement.
func (r *Runtime) disposeAll() {
	r.mu.Lock()
	handles := make([]*handle, 0, len(r.live))
	for h := range r.live {
		handles = append(handles, h)
	}
	r.mu.Unlock()
	for _, h := range handles {
		h.Terminate()
	}
	for _, h := range handles {
		// Best-effort wait; 10s ceiling so disposal never hangs.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		h.WaitForExit(ctx)
		cancel()
	}
}

// tailReader is a tiny cursor-free reader over a bytes.Buffer. The
// in-memory buffer is the whole tail; ReadFrom(offset) returns the delta
// since offset. Lossy semantics apply if the buffer overflowed.
type tailReader struct {
	mu        sync.Mutex
	buf       *bytes.Buffer
	spillPath string
}

func newTailReader() *tailReader {
	return &tailReader{}
}

// ReadFrom returns the bytes captured since fromByte (dsh OutputReader).
func (t *tailReader) ReadFrom(fromByte int64) subprocess.OutputRead {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.buf == nil {
		return subprocess.OutputRead{NextOffset: fromByte}
	}
	data := t.buf.Bytes()
	if fromByte < 0 {
		fromByte = 0
	}
	if fromByte > int64(len(data)) {
		// Caller's offset slid past what we still have — lossy.
		return subprocess.OutputRead{
			Text:       string(data),
			NextOffset: int64(len(data)),
			Lossy:      true,
			SpillPath:  t.spillPath,
		}
	}
	return subprocess.OutputRead{
		Text:       string(data[fromByte:]),
		NextOffset: int64(len(data)),
		SpillPath:  t.spillPath,
	}
}

// envSlice converts a map back to the os/exec []string form.
func envSlice(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// mergeEnv layers overrides onto base (later wins).
func mergeEnv(base, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overrides))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overrides {
		if v == "" {
			delete(out, k) // tombstone semantics (dsh contract)
			continue
		}
		out[k] = v
	}
	return out
}
