//go:build !windows

package shell

import "os"

// openSpill creates a private temp file for stream overflow (POSIX:
// 0o600 owner-only). The temp dir inherits the system's secure-tmp
// semantics (usually /tmp with the sticky bit).
func openSpill() (*os.File, string, error) {
	f, err := os.CreateTemp("", "goharness-shell-*.log")
	if err != nil {
		return nil, "", err
	}
	if err := os.Chmod(f.Name(), 0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, "", err
	}
	return f, f.Name(), nil
}
