//go:build windows

package shell

import "os"

// openSpill creates a private temp file for stream overflow (Windows).
// os.CreateTemp under %TEMP% yields a file whose DACL grants the
// creating user, SYSTEM, and Administrators full access by default —
// reasonably private for the user's own temp dir. DACL tightening via
// SetNamedSecurityInfoW is deferred to a follow-up (matches the
// Phase A scope: command output spill, not yet a sandbox boundary).
func openSpill() (*os.File, string, error) {
	f, err := os.CreateTemp("", "goharness-shell-*.log")
	if err != nil {
		return nil, "", err
	}
	return f, f.Name(), nil
}
