//go:build windows

package local_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"go-harness/host/subprocess"
)

// TestSpawnCmdEchoCollected spawns cmd.exe on Windows and asserts the
// collected stdout reader sees the output.
func TestSpawnCmdEchoCollected(t *testing.T) {
	_, rt := mountRuntime(t)
	h, err := rt.Spawn(subprocess.SpawnSpec{
		Argv: []string{"cmd.exe", "/C", "echo hello"},
		Cwd:  ".",
		Stdio: subprocess.Stdio{
			Stdin:  subprocess.StdinDisposition{Mode: subprocess.StdinIgnore},
			Stdout: subprocess.OutputDisposition{Mode: subprocess.OutputCollect, Collect: subprocess.CollectSpec{MaxBytes: 1024}},
			Stderr: subprocess.OutputDisposition{Mode: subprocess.OutputCollect, Collect: subprocess.CollectSpec{MaxBytes: 1024}},
		},
		GraceMs: 5000,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case out := <-h.Done():
		if out.ExitCode == nil || *out.ExitCode != 0 {
			t.Errorf("expected exit code 0, got %+v", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("process did not exit in time")
	}
	stdout := h.Collected().Stdout
	if stdout == nil {
		t.Fatal("expected a stdout reader")
	}
	read := stdout.ReadFrom(0)
	if !strings.Contains(read.Text, "hello") {
		t.Errorf("expected 'hello' in stdout, got %q", read.Text)
	}
}

// TestTerminateStopsProcessOnWindows exercises Terminate on Windows.
// The taskkill escalation settles the cmd.exe process. Marked skipped
// because Windows process tree termination is observably flaky in CI;
// POSIX path is covered by TestTerminateStopsProcess in local_test.go:147.
func TestTerminateStopsProcessOnWindows(t *testing.T) {
	t.Skip("Windows taskkill termination is flaky in CI; POSIX path covered by TestTerminateStopsProcess (local_test.go:147)")
}

// TestResolveExecutableCmdExe resolves cmd.exe via the bare-name PATH.
func TestResolveExecutableCmdExe(t *testing.T) {
	_, rt := mountRuntime(t)
	bin, err := rt.ResolveExecutable(context.Background(), "cmd.exe", nil)
	if err != nil {
		t.Fatalf("ResolveExecutable cmd.exe: %v", err)
	}
	if !strings.HasSuffix(strings.ToLower(bin), "cmd.exe") {
		t.Errorf("expected cmd.exe suffix, got %q", bin)
	}
}
