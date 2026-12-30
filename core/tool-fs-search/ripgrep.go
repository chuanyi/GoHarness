package toolfssearch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"go-harness/core/tool-fs-search/rgbin"
)

// ErrUnsupported is returned when the host's GOOS/GOARCH has no
// vendored ripgrep binary. The plugin's Apply path catches this and
// surfaces the dsh verbatim error at install time (fail-closed).
var ErrUnsupported = errors.New("ripgrep: no vendored binary for this platform (vendor one via core/tool-fs-search/rgbin/zstdpack)")

var (
	resolveOnce  sync.Once
	resolvedPath atomic.Value // string
	resolveErr   error
)

// ResolvePath returns the absolute path to the ripgrep binary,
// decompressing the embedded zstd blob to a tempdir on first call.
// Subsequent calls return the cached path.
//
// The tempdir lives at os.TempDir()/go-harness-rg-<pid>-<rand>/; it
// is left in place for the process lifetime (other tool instances
// and the model itself re-invoke ResolvePath during the same
// process). On Linux/Darwin the binary is chmod'd 0755.
func ResolvePath() (string, error) {
	resolveOnce.Do(func() {
		if !rgbin.Available() {
			resolveErr = fmt.Errorf("%w (GOOS=%s GOARCH=%s)", ErrUnsupported, os.Getenv("GOOS"), os.Getenv("GOARCH"))
			return
		}
		dir, err := os.MkdirTemp("", "go-harness-rg-*")
		if err != nil {
			resolveErr = fmt.Errorf("ripgrep: mkdir temp: %w", err)
			return
		}
		exeName := "rg"
		if isWindows {
			exeName = "rg.exe"
		}
		full := filepath.Join(dir, exeName)
		if err := writeBinary(full); err != nil {
			resolveErr = fmt.Errorf("ripgrep: write binary: %w", err)
			return
		}
		// OpenFile on Windows doesn't honor unix mode bits; chmod
		// is a no-op there but harmless. On POSIX, MkdirTemp defaults
		// to 0700; we make the file 0755 explicitly to ensure
		// exec.LookPath succeeds even if the umask is tight.
		if !isWindows {
			if err := os.Chmod(full, 0o755); err != nil {
				resolveErr = fmt.Errorf("ripgrep: chmod: %w", err)
				return
			}
		}
		resolvedPath.Store(full)
	})
	if resolveErr != nil {
		return "", resolveErr
	}
	return resolvedPath.Load().(string), nil
}

// writeBinary decompresses the vendored ripgrep into path. A partial file
// is removed on failure so a later process never runs a truncated binary.
func writeBinary(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	err = rgbin.Extract(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// isWindows avoids an os-specific build tag at file scope (the
// binary exists for non-windows too, just with no .exe suffix).
var isWindows = os.PathSeparator == '\\' && os.PathListSeparator == ';'
