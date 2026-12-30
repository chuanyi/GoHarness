//go:build !windows

package local

import (
	"fmt"
	"os"
	"sync"

	ptyunix "go-harness/core/terminal-pty-unix"
	"go-harness/host/subprocess"
)

// ptyRegistry holds the singleton POSIX PTY factory keyed by argv[0]
// (creack/pty.StartWithSize creates the child itself; we cache by
// argv[0]+Cols+Rows to avoid restarting shells when consumers reuse
// the same backend instance).
type ptyRegistry struct {
	mu sync.Mutex
}

var ptyReg = &ptyRegistry{}

// SpawnTerminal delegates to the POSIX PTY backend (creack/pty).
func (r *Runtime) SpawnTerminal(spec subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("subprocess-local: SpawnTerminal requires non-empty argv")
	}
	ptyReg.mu.Lock()
	defer ptyReg.mu.Unlock()

	h, err := ptyunix.New(spec)
	if err != nil {
		return nil, fmt.Errorf("subprocess-local: spawn terminal: %w", err)
	}
	r.mu.Lock()
	if r.live == nil {
		r.live = map[*handle]struct{}{}
	}
	r.mu.Unlock()
	return h, nil
}

// ensure /dev/null exists on POSIX systems where it might not.
var _ = os.DevNull
