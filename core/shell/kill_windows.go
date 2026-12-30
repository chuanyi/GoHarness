//go:build windows

package shell

import (
	"errors"
	"fmt"
	"os/exec"
	"time"

	"go-harness/host/subprocess"
)

// killTree on Windows uses taskkill /T /F (tree-force) to terminate
// the process and all descendants. Mirrors dsh subprocess-local
// spawn.ts:281,326-328. Grace is unused because taskkill /F is a hard
// kill; pre-/F taskkill without /F (graceful WM_CLOSE / Ctrl+Break)
// is best-effort and skipped to match dsh semantics.
func killTree(cmd *exec.Cmd, grace time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = grace
	pid := cmd.Process.Pid

	tk := exec.Command("taskkill", "/PID", fmt.Sprintf("%d", pid), "/T", "/F")
	subprocess.HideConsole(tk)
	if err := tk.Run(); err != nil {
		var notFound *exec.Error
		if errors.As(err, &notFound) && errors.Is(notFound.Err, exec.ErrNotFound) {
			// taskkill.exe not on PATH (e.g. nanoserver); fall back
			// to direct process kill.
			return cmd.Process.Kill()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// taskkill exit code != 0 — typically "process not
			// found" (128) which means our kill target already
			// exited. Treat as success.
			return nil
		}
		return err
	}
	return nil
}
