//go:build !windows && cgo

package terminalptyunix

import (
	"fmt"
	"io"
	"os/exec"
	"sync"

	"github.com/creack/pty"

	"go-harness/host/subprocess"
)

// Handle is the POSIX forkpty-backed subprocess.TerminalHandle.
type Handle struct {
	cmd      *exec.Cmd
	master   *os.File
	pid      int
	mu       sync.Mutex
	closed   bool
	done     chan subprocess.Outcome
	doneOnce sync.Once
}

// New spawns one POSIX PTY session via forkpty.
func New(spec subprocess.TerminalSpawnSpec) (*Handle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("terminal-pty-unix: argv must contain a program")
	}

	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Cwd
	if spec.Env != nil {
		cmd.Env = osEnviron(spec.Env)
	}
	cmd.SysProcAttr = sysProcAttr()

	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(spec.Rows), Cols: uint16(spec.Cols)})
	if err != nil {
		return nil, fmt.Errorf("terminal-pty-unix: pty start: %w", err)
	}

	h := &Handle{
		cmd:    cmd,
		master: master,
		pid:    cmd.Process.Pid,
		done:   make(chan subprocess.Outcome, 1),
	}
	go h.wait()

	if spec.Signal != nil {
		go func() {
			<-spec.Signal.Done()
			_ = h.Terminate()
		}()
	}
	return h, nil
}

// osEnviron converts an env map to os/exec's []string form.
func osEnviron(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		if v == "" {
			continue
		}
		out = append(out, k+"="+v)
	}
	return out
}

func (h *Handle) PID() int                        { return h.pid }
func (h *Handle) Output() io.Reader               { return h.master }
func (h *Handle) Done() <-chan subprocess.Outcome { return h.done }

func (h *Handle) Write(data string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return fmt.Errorf("terminal-pty-unix: handle closed")
	}
	_, err := h.master.Write([]byte(data))
	return err
}

func (h *Handle) Resize(cols, rows int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	return pty.Setsize(h.master, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

func (h *Handle) InspectForeground() (subprocess.TerminalForeground, error) {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return subprocess.TerminalForeground{}, fmt.Errorf("terminal-pty-unix: handle closed")
	}
	return subprocess.TerminalForeground{
		ProcessGroupId: h.pid,
		InputWaiting:   false,
	}, nil
}

func (h *Handle) InspectActivity() subprocess.TerminalActivity {
	return subprocess.TerminalActivity{State: "unknown", Revision: 0}
}

func (h *Handle) SignalForeground(_ subprocess.TerminalSignalName) (int, error) {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return 0, fmt.Errorf("terminal-pty-unix: handle closed")
	}
	return h.pid, nil
}

func (h *Handle) Terminate() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	h.mu.Unlock()

	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Signal(unixSIGTERM())
	}
	if h.master != nil {
		_ = h.master.Close()
	}
	return nil
}

func (h *Handle) wait() {
	err := h.cmd.Wait()
	out := subprocess.Outcome{}
	if err != nil {
		if h.cmd.ProcessState != nil {
			if status, ok := h.cmd.ProcessState.Sys().(syscallWaitStatus); ok {
				if status.Signaled() {
					out.Signal = status.Signal().String()
				} else {
					code := status.ExitStatus()
					out.ExitCode = &code
				}
				return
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
