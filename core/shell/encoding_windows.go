//go:build windows

package shell

// PwshEncodingPrefix returns a PowerShell snippet that, when prepended
// to a user command, forces the pwsh subprocess to emit UTF-8 on its
// stdout/stderr pipes. Without this, pwsh defaults to the system OEM
// codepage (CP936/GBK on Chinese Windows, similar on other locales) —
// Windows Terminal renders the bytes correctly under the active
// codepage, but the web frontend (which assumes UTF-8) sees mojibake.
//
// Both [Console]::OutputEncoding (ConsoleHost output) and
// $OutputEncoding (pipeline / redirected output — the path Go's
// os/exec captures) must be set; try/catch guards against PowerShell
// 5.x errors when there's no real console (nul handle).
//
// The prefix is prepended to the user command in the Execute closure
// so the model never sees it (trace shows the original command; pwsh
// sees the wrapped script). Exported so both pwsh-sandbox and the
// shared ShellEncodingPrefix router in shell.go can use it.
func PwshEncodingPrefix() string {
	return `try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch {}; ` +
		`$OutputEncoding = [System.Text.Encoding]::UTF8; `
}
