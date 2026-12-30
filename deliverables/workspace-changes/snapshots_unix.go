//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package workspacechanges

import (
	"errors"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func privateName() string { return "go-harness-snapshots-" + strconv.Itoa(os.Geteuid()) }

func createPrivate(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

func checkPrivate(root *os.Root) error {
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("unsafe snapshot directory")
	}
	return nil
}

func reparse(i os.FileInfo) bool { return i.Mode()&os.ModeSymlink != 0 }

func lockSnapshot(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errBusy
	}
	return err
}
