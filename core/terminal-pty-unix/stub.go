//go:build !windows && !cgo

package terminalptyunix

import (
	"fmt"
	"io"

	"go-harness/host/subprocess"
)

// Handle is a stub subprocess.TerminalHandle that fails every I/O
// call. Used when the binary is compiled with CGO_ENABLED=0; PTY
// I/O is unavailable in that mode.
type Handle struct{}

// New is the CGO_ENABLED=0 entry point — always fails.
func New(spec subprocess.TerminalSpawnSpec) (*Handle, error) {
	return nil, fmt.Errorf("terminal-pty-unix: pty unavailable: cgo disabled (rebuild with CGO_ENABLED=1 to enable)")
}

func (h *Handle) PID() int { return 0 }

func (h *Handle) Output() io.Reader { return nil }

func (h *Handle) Done() <-chan subprocess.Outcome {
	ch := make(chan subprocess.Outcome)
	close(ch)
	return ch
}

func (h *Handle) Write(data string) error {
	return fmt.Errorf("terminal-pty-unix: pty unavailable: cgo disabled")
}

func (h *Handle) Resize(cols, rows int) error {
	return fmt.Errorf("terminal-pty-unix: pty unavailable: cgo disabled")
}

func (h *Handle) InspectForeground() (subprocess.TerminalForeground, error) {
	return subprocess.TerminalForeground{}, fmt.Errorf("terminal-pty-unix: pty unavailable: cgo disabled")
}

func (h *Handle) InspectActivity() subprocess.TerminalActivity {
	return subprocess.TerminalActivity{State: "unknown", Revision: 0}
}

func (h *Handle) SignalForeground(_ subprocess.TerminalSignalName) (int, error) {
	return 0, fmt.Errorf("terminal-pty-unix: pty unavailable: cgo disabled")
}

func (h *Handle) Terminate() error {
	return nil
}
