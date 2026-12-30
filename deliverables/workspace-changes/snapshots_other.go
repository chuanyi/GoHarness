//go:build !windows && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package workspacechanges

import (
	"errors"
	"os"
)

func privateName() string { return "go-harness-snapshots" }

func checkPrivate(*os.Root) error { return errors.ErrUnsupported }

func createPrivate(string) error { return errors.ErrUnsupported }

func reparse(os.FileInfo) bool { return true }

func lockSnapshot(*os.File) error { return errors.ErrUnsupported }
