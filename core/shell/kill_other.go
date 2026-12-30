//go:build !windows

package shell

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// killTree sends SIGTERM to the process group, waits up to grace, then
// escalates to SIGKILL. Mirrors dsh packages/subprocess/
// subprocess-local/src/spawn.ts:432-453 (SIGTERM → graceMs → SIGKILL).
//
// Requires that LocalRuntime.Start set Setpgid: true so the child is
// a process-group leader; otherwise the group id is the parent
// (go-harness) and Kill(-pgid, ...) would terminate the harness itself.
func killTree(cmd *exec.Cmd, grace time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid

	pgid, errPgid := syscall.Getpgid(pid)
	sendTerm := func() {
		if errPgid == nil {
			if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGTERM)
			}
			return
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	sendKill := func() {
		if errPgid == nil {
			if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			return
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}

	sendTerm()
	if grace > 0 {
		time.Sleep(grace)
	}
	sendKill()
	return nil
}
