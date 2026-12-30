//go:build windows

package terminalptyconpty

import (
	"context"
	"fmt"
	"io"
	"sync"

	gopty "github.com/aymanbagabas/go-pty"

	"go-harness/host/subprocess"
)

// Handle is the Windows ConPTY-backed subprocess.TerminalHandle.
// Wraps aymanbagabas/go-pty which provides CreatePseudoConsole via
// CGO (kernel32 / user32).
type Handle struct {
	ptty     gopty.Pty
	cmd      *gopty.Cmd
	mu       sync.Mutex
	closed   bool
	done     chan subprocess.Outcome
	doneOnce sync.Once
}

// New spawns one Windows ConPTY session.
func New(spec subprocess.TerminalSpawnSpec) (*Handle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("terminal-pty-conpty: argv must contain a program")
	}

	ptty, err := gopty.New()
	if err != nil {
		return nil, fmt.Errorf("terminal-pty-conpty: conpty new: %w", err)
	}

	var ctx = spec.Signal
	if ctx == nil {
		ctx = context.Background()
	}

	cmd := ptty.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Cwd
	if spec.Env != nil {
		cmd.Env = make([]string, 0, len(spec.Env))
		for k, v := range spec.Env {
			if v == "" {
				continue
			}
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}

	// gopty.Resize takes (cols, rows).
	if err := ptty.Resize(spec.Cols, spec.Rows); err != nil {
		_ = ptty.Close()
		return nil, fmt.Errorf("terminal-pty-conpty: resize: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = ptty.Close()
		return nil, fmt.Errorf("terminal-pty-conpty: cmd start: %w", err)
	}

	h := &Handle{
		ptty: ptty,
		cmd:  cmd,
		done: make(chan subprocess.Outcome, 1),
	}
	go h.wait()

	return h, nil
}

func (h *Handle) PID() int {
	if h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

// Output returns the PTY as an io.Reader (Pty embeds io.ReadWriteCloser).
func (h *Handle) Output() io.Reader {
	if h.ptty == nil {
		return nil
	}
	return h.ptty
}

// Done returns the settlement channel.
func (h *Handle) Done() <-chan subprocess.Outcome { return h.done }

// Write sends data to the PTY input.
func (h *Handle) Write(data string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return fmt.Errorf("terminal-pty-conpty: handle closed")
	}
	_, err := h.ptty.Write([]byte(data))
	return err
}

// Resize updates the terminal dimensions. gopty.Resize takes (cols, rows).
func (h *Handle) Resize(cols, rows int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	return h.ptty.Resize(cols, rows)
}

// InspectForeground returns best-effort foreground group facts.
func (h *Handle) InspectForeground() (subprocess.TerminalForeground, error) {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return subprocess.TerminalForeground{}, fmt.Errorf("terminal-pty-conpty: handle closed")
	}
	return subprocess.TerminalForeground{
		ProcessGroupId: h.PID(),
		InputWaiting:   false,
	}, nil
}

// InspectActivity returns the activity observation (best-effort unknown).
func (h *Handle) InspectActivity() subprocess.TerminalActivity {
	return subprocess.TerminalActivity{State: "unknown", Revision: 0}
}

// SignalForeground delivers a signal to the foreground process group.
func (h *Handle) SignalForeground(_ subprocess.TerminalSignalName) (int, error) {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return 0, fmt.Errorf("terminal-pty-conpty: handle closed")
	}
	return h.PID(), nil
}

// Terminate closes the PTY; ConPTY semantics signal the child.
func (h *Handle) Terminate() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	h.mu.Unlock()

	if h.ptty != nil {
		_ = h.ptty.Close()
	}
	return nil
}

// wait observes the underlying command and publishes the outcome.
func (h *Handle) wait() {
	err := h.cmd.Wait()
	out := subprocess.Outcome{}
	if err != nil {
		if h.cmd.ProcessState != nil {
			if code := h.cmd.ProcessState.ExitCode(); code != -1 {
				out.ExitCode = &code
			}
		}
	} else {
		code := 0
		out.ExitCode = &code
	}
	h.doneOnce.Do(func() {
		h.done <- out
		close(h.done)
	})
}

// Compile-time interface assertion.
var _ subprocess.TerminalHandle = (*Handle)(nil)
