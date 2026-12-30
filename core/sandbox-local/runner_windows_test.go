//go:build windows

package sandboxlocal

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// confineChildEnv makes the test binary act as the `go-harness confine`
// runner (os.Args after the program name are the runner arguments).
const confineChildEnv = "SANDBOXLOCAL_CONFINE_RUNNER"

func TestMain(m *testing.M) {
	if os.Getenv(confineChildEnv) == "1" {
		os.Exit(RunConfine(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runConfined runs argv under the runner with piped stdio, the way the
// shell tool does, and returns combined output and exit code.
func runConfined(t *testing.T, workspace, mode string, argv ...string) (string, int) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--workspace", workspace, "--mode", mode, "--"}, argv...)
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), confineChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run runner: %v", err)
	}
	return string(out), code
}

// Regression: the confined child used to die in DLL initialization
// (0xC0000142 = 3221225794) on every shell tool call — CreateProcessWithTokenW
// with CREATE_NO_WINDOW — and piped grandchildren failed until the token's
// default DACL named a restricting SID.
func TestConfineRunsShellWithOutputAndExitCode(t *testing.T) {
	ws := t.TempDir()
	out, code := runConfined(t, ws, "workspace-write", "cmd", "/c", "echo hello-confined")
	if code != 0 || !strings.Contains(out, "hello-confined") {
		t.Fatalf("code=%d (0xC0000142=3221225794 is the DLL-init failure) out=%q", code, out)
	}
	if _, code := runConfined(t, ws, "workspace-write", "cmd", "/c", "exit 7"); code != 7 {
		t.Fatalf("exit code not mirrored: %d", code)
	}
}

func TestConfineWriteBoundaryAndNestedPipes(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir() // not granted to the confined token
	script := strings.Join([]string{
		"echo in> inside.txt",
		"(echo out> \"" + filepath.Join(outside, "outside.txt") + "\") 2>nul",
		"echo nested-pipe | findstr nested",
	}, " & ")
	out, code := runConfined(t, ws, "workspace-write", "cmd", "/c", script)
	if code != 0 || !strings.Contains(out, "nested-pipe") {
		t.Fatalf("nested pipe failed: code=%d out=%q", code, out)
	}
	if _, err := os.Stat(filepath.Join(ws, "inside.txt")); err != nil {
		t.Fatalf("workspace write denied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "outside.txt")); err == nil {
		t.Fatal("write outside the workspace was allowed")
	}

	ro := t.TempDir()
	out, _ = runConfined(t, ro, "read-only", "cmd", "/c", "(echo x> ro.txt) 2>nul & echo ro-ran")
	if !strings.Contains(out, "ro-ran") {
		t.Fatalf("read-only child did not run: %q", out)
	}
	if _, err := os.Stat(filepath.Join(ro, "ro.txt")); err == nil {
		t.Fatal("read-only mode allowed a workspace write")
	}
}
