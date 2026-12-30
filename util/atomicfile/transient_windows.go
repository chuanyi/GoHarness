//go:build windows

package atomicfile

import (
	"errors"
	"syscall"
)

// Windows error codes a replace-rename returns while another handle
// holds the target open.
const (
	errorAccessDenied     syscall.Errno = 5
	errorSharingViolation syscall.Errno = 32
	errorLockViolation    syscall.Errno = 33
)

func transientRenameError(err error) bool {
	return errors.Is(err, errorAccessDenied) || errors.Is(err, errorSharingViolation) || errors.Is(err, errorLockViolation)
}
