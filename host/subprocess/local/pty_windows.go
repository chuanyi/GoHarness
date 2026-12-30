//go:build windows

package local

import (
	"fmt"

	ptycon "go-harness/core/terminal-pty-conpty"
	"go-harness/host/subprocess"
)

// SpawnTerminal delegates to the Windows ConPTY backend
// (aymanbagabas/go-pty).
func (r *Runtime) SpawnTerminal(spec subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("subprocess-local: SpawnTerminal requires non-empty argv")
	}
	h, err := ptycon.New(spec)
	if err != nil {
		return nil, fmt.Errorf("subprocess-local: spawn terminal: %w", err)
	}
	return h, nil
}
