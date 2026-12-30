//go:build !windows

package shell

// ConsoleDecodeFunc is a no-op stub on non-Windows platforms — bash
// emits UTF-8 natively there and there is no OEM-codepage concept to
// fall back to. The Windows implementation lives in
// codepage_windows.go; this stub keeps the symbol set consistent
// across platforms.
func ConsoleDecodeFunc() func([]byte) string {
	return nil
}
