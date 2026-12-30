//go:build windows

package shell

import (
	"os/exec"

	"go-harness/host/subprocess"
)

// Windows uses taskkill to walk the process tree. Shell I/O is piped,
// so the command can start without a console window.
func setProcessGroup(cmd *exec.Cmd) { subprocess.HideConsole(cmd) }
