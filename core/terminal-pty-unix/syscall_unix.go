//go:build !windows && cgo

package terminalptyunix

import (
	"os/exec"
	"syscall"
)

func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func unixSIGTERM() syscall.Signal {
	return syscall.SIGTERM
}

type syscallWaitStatus = syscall.WaitStatus

// keep os/exec import honest
var _ = exec.Command
