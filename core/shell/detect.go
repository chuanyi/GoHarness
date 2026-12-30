package shell

import (
	"fmt"
	"os/exec"
	"runtime"
)

// DetectAvailableShells returns shells available on this host in
// priority order (dsh tool registration order). Windows prefers
// PowerShell Core (pwsh) over Windows PowerShell, then Git-for-
// Windows bash, then cmd.exe as fallback. POSIX prefers bash over sh.
func DetectAvailableShells() []ShellSpec {
	if runtime.GOOS == "windows" {
		return detectWindows()
	}
	return detectPOSIX()
}

func detectWindows() []ShellSpec {
	var out []ShellSpec
	if _, err := exec.LookPath("pwsh.exe"); err == nil {
		out = append(out, ShellSpec{
			Kind: ShellPwsh, Name: "pwsh.exe",
			Extras: []string{"-NoProfile", "-NonInteractive"},
			Arg:    "-Command",
		})
	}
	if _, err := exec.LookPath("powershell.exe"); err == nil {
		out = append(out, ShellSpec{
			Kind: ShellPwsh, Name: "powershell.exe",
			Extras: []string{"-NoProfile", "-NonInteractive"},
			Arg:    "-Command",
		})
	}
	if _, err := exec.LookPath("bash.exe"); err == nil {
		out = append(out, ShellSpec{Kind: ShellBash, Name: "bash.exe", Arg: "-c"})
	}
	// cmd.exe is the universal fallback on Windows; always available.
	out = append(out, ShellSpec{Kind: ShellCmd, Name: "cmd.exe", Arg: "/C"})
	return out
}

func detectPOSIX() []ShellSpec {
	var out []ShellSpec
	if _, err := exec.LookPath("bash"); err == nil {
		out = append(out, ShellSpec{Kind: ShellBash, Name: "bash", Arg: "-c"})
	}
	if _, err := exec.LookPath("sh"); err == nil {
		out = append(out, ShellSpec{Kind: ShellSh, Name: "sh", Arg: "-c"})
	}
	return out
}

// ResolveShell picks a shell by Kind or Name (matches either field).
// Empty ⇒ first available. Returns an error when the requested shell
// isn't present on the host.
func ResolveShell(name string, available []ShellSpec) (ShellSpec, error) {
	if name == "" {
		if len(available) == 0 {
			return ShellSpec{}, fmt.Errorf("shell: no shells available on this host")
		}
		return available[0], nil
	}
	for _, s := range available {
		if string(s.Kind) == name || s.Name == name {
			return s, nil
		}
	}
	return ShellSpec{}, fmt.Errorf("shell: requested shell %q not available (have: %v)", name, available)
}
