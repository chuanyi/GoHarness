package subprocess

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// HideConsole prevents a pipe-backed command from opening a console window.
func HideConsole(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	cmd.SysProcAttr.HideWindow = true
}
