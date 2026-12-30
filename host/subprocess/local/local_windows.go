//go:build windows

package local

import (
	"fmt"
	"os/exec"
	"syscall"

	"go-harness/host/subprocess"
)

var _ = syscall.WaitStatus{} // keep syscall import for the SysProcAttr

// CREATE_NEW_PROCESS_GROUP (Windows): the child becomes the root of a
// new process group so taskkill /T /F can address the tree.
const createNewProcessGroup = 0x00000200

// configureSysProcAttr sets SysProcAttr on Windows.
func configureSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// extractOutcome translates a *exec.ExitError into a subprocess.Outcome
// on Windows. Use the ExitError's exit code; signal info is unavailable
// on Windows (taskkill /F is reported as a non-zero exit).
func extractOutcome(err error, out subprocess.Outcome) subprocess.Outcome {
	if exitErr, ok := err.(*exec.ExitError); ok {
		code := exitErr.ExitCode()
		if code == -1 {
			code = 1 // terminated (e.g., taskkill /F)
		}
		out.ExitCode = &code
		return out
	}
	if err == nil {
		code := 0
		out.ExitCode = &code
		return out
	}
	code := 1
	out.ExitCode = &code
	return out
}

// escalateOnPlatform runs taskkill /T /F against the process tree.
func escalateOnPlatform(h *handle) {
	// taskkill /T /F /PID <pid> — Windows-specific force-tree-kill.
	_ = exec.Command("taskkill", "/T", "/F", "/PID", fmt.Sprint(h.pid)).Run()
}
