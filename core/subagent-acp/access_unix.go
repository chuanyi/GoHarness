//go:build unix

package subagentacp

import (
	"os"
)

// unixAccessX probes X_OK via a directory listing; mode-600 directories
// return "permission denied" on open() which surfaces as spawn EACCES.
func unixAccessX(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_ = f.Close()
	return nil
}