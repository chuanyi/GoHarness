//go:build !windows

package shell

// PwshEncodingPrefix is a no-op stub on non-Windows platforms — pwsh
// is Windows-only and the real implementation lives in
// encoding_windows.go. The stub keeps ShellEncodingPrefix's switch
// resolvable on every platform so the symbol set is consistent.
func PwshEncodingPrefix() string {
	return ""
}
