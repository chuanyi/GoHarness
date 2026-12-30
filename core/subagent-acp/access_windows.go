//go:build windows

package subagentacp

import "os"

// unixAccessX on Windows: any directory whose Stat() succeeded is
// considered usable as a cwd. The X_OK analog on Windows is the
// FILE_LIST_DIRECTORY right, which os.Stat() doesn't surface; the
// subprocess seam surfaces EACCES at spawn time if the directory is
// genuinely inaccessible, which the caller observes through the OnError
// sink.
func unixAccessX(path string) error {
	_, err := os.Stat(path)
	return err
}
