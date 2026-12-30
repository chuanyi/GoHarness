//go:build !windows

package local

import (
	"os/exec"
	"syscall"
	"time"

	"go-harness/host/subprocess"
)

// configureSysProcAttr sets SysProcAttr on POSIX: Setpgid so the child
// becomes its own process-group leader, enabling tree-scoped kill via
// `kill(-pgid, ...)`.
func configureSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// extractOutcome translates a *exec.ExitError into a subprocess.Outcome
// (POSIX uses WaitStatus).
func extractOutcome(err error, out subprocess.Outcome) subprocess.Outcome {
	if exitErr, ok := err.(*exec.ExitError); ok {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if status.Signaled() {
				out.Signal = status.Signal().String()
			} else {
				code := status.ExitStatus()
				out.ExitCode = &code
			}
			return out
		}
	} else if err == nil {
		code := 0
		out.ExitCode = &code
		return out
	}
	code := 1
	out.ExitCode = &code
	return out
}

// exited reports whether the process has already been reaped. It lives in
// this non-Windows file (its only caller) so a Windows-side unused-code lint
// cannot flag it again — 8bff07a4 deleted it that way and broke Linux builds.
func (h *handle) exited() bool {
	select {
	case <-h.doneCh():
		return true
	default:
		return false
	}
}

// escalateOnPlatform performs POSIX tree-scoped SIGTERM→grace→SIGKILL.
func escalateOnPlatform(h *handle) {
	pgid := h.pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	grace := time.Duration(h.graceMs) * time.Millisecond
	if grace <= 0 {
		grace = 3 * time.Second
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if h.exited() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}
