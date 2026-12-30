//go:build !windows

package shell

import (
	"os/exec"
	"syscall"
)

// setProcessGroup sets Setpgid on the child so killTree can signal
// the process group (-pgid) without affecting go-harness itself.
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}
