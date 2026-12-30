//go:build !windows

package subprocess

import "os/exec"

// HideConsole has no effect on non-Windows platforms.
func HideConsole(_ *exec.Cmd) {}
