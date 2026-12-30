//go:build !windows

package atomicfile

// POSIX rename replaces an open target; a failure is not transient.
func transientRenameError(error) bool { return false }
