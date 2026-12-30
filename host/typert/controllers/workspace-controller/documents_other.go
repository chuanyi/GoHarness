//go:build !windows

package workspacecontroller

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// platformDocumentsDirectory resolves the user's Documents folder like dsh:
// xdg-user-dir DOCUMENTS on Linux (unavailable when XDG reports the home
// directory), ~/Documents elsewhere.
func platformDocumentsDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "linux" {
		out, err := exec.Command("xdg-user-dir", "DOCUMENTS").Output()
		if err != nil {
			return "", errors.New("system Documents directory is unavailable")
		}
		dir := strings.TrimRight(string(out), "\r\n")
		if dir == "" || filepath.Clean(dir) == filepath.Clean(home) {
			return "", errors.New("system Documents directory is unavailable")
		}
		return dir, nil
	}
	return filepath.Join(home, "Documents"), nil
}
