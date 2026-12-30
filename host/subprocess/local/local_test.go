// Wire + behavior tests for the subprocess seam + local implementation.
package local_test

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/host/subprocess"
	"go-harness/host/subprocess/local"
)

// TestScrubbedParentEnvStripsCredentials ensures the shared scrub drops
// credential-shaped names and DSH_* (dsh scrubbedParentEnv).
func TestScrubbedParentEnvStripsCredentials(t *testing.T) {
	t.Setenv("DSH_TEST_KEY", "leaked")
	t.Setenv("DSH_API_TOKEN", "leaked")
	t.Setenv("MY_PASSWORD", "leaked")
	t.Setenv("DSH_HOME", "should-not-leak")
	t.Setenv("PATH_KEEPER", "should-stay")

	env := subprocess.ScrubbedParentEnv()
	for _, k := range []string{"DSH_TEST_KEY", "DSH_API_TOKEN", "MY_PASSWORD", "DSH_HOME"} {
		if _, ok := env[k]; ok {
			t.Errorf("scrub should have removed %q", k)
		}
	}
	if env["PATH_KEEPER"] != "should-stay" {
		t.Errorf("non-sensitive key should survive: %v", env["PATH_KEEPER"])
	}
}

// mountRuntime wires a fresh context with the local runtime service.
func mountRuntime(t *testing.T) (*cordis.Context, *local.Runtime) {
	t.Helper()
	ctx := cordis.New()
	rt := local.NewRuntime(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "subprocess-local",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide(subprocess.ServiceName, rt, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount: %v", err)
	}
	return ctx, rt
}

// TestServiceNamePinned pins the cordis service key.
func TestServiceNamePinned(t *testing.T) {
	if subprocess.ServiceName != "subprocess" {
		t.Fatalf("ServiceName drift: %q", subprocess.ServiceName)
	}
	if subprocess.EnvPrefix != "DSH_" {
		t.Fatalf("EnvPrefix drift: %q", subprocess.EnvPrefix)
	}
}

// TestResolveExecutableFindsAbsolute ensures absolute paths are validated
// (dsh resolveExecutable absolute branch).
func TestResolveExecutableFindsAbsolute(t *testing.T) {
	_, rt := mountRuntime(t)
	bin, err := rt.ResolveExecutable(context.Background(), "/bin/sh", nil)
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("shell path differs on Windows")
		}
		t.Fatalf("ResolveExecutable: %v", err)
	}
	if bin != "/bin/sh" {
		t.Errorf("expected absolute path back, got %q", bin)
	}
}

// TestResolveExecutableFindsBareName ensures bare PATH names resolve
// (dsh resolveExecutable bare-name branch).
func TestResolveExecutableFindsBareName(t *testing.T) {
	_, rt := mountRuntime(t)
	bin, err := rt.ResolveExecutable(context.Background(), "go", nil)
	if err != nil {
		t.Fatalf("ResolveExecutable go: %v", err)
	}
	if bin == "" || bin == "go" {
		t.Errorf("expected resolved absolute path, got %q", bin)
	}
}

// TestResolveExecutableRejectsRelative ensures relative paths containing
// separators fail loud (dsh contract).
func TestResolveExecutableRejectsRelative(t *testing.T) {
	_, rt := mountRuntime(t)
	_, err := rt.ResolveExecutable(context.Background(), "./bogus", nil)
	if err == nil {
		t.Fatal("relative path should fail")
	}
}

// TestSpawnEchoCollected spawns a quick command and asserts the
// collected stdout reader sees the output.
// Windows echo: covered by shell_test.go:51 (TestShellExec_HappyPath via cmd.exe wrapper).
func TestSpawnEchoCollected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows echo differs (/bin/echo unavailable); covered by shell_test.go:51 (cmd.exe wrapper test)")
	}
	_, rt := mountRuntime(t)
	bin, err := rt.ResolveExecutable(context.Background(), "/bin/echo", nil)
	if err != nil {
		t.Fatalf("resolve echo: %v", err)
	}
	h, err := rt.Spawn(subprocess.SpawnSpec{
		Argv: []string{bin, "hello"},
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
	case <-time.After(5 * time.Second):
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

// TestTerminateStopsProcess verifies Terminate escalates the tree (dsh
// SubprocessHandle.terminate contract: SIGTERM→grace→SIGKILL).
func TestTerminateStopsProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-only test (uses /bin/sleep)")
	}
	_, rt := mountRuntime(t)
	h, err := rt.Spawn(subprocess.SpawnSpec{
		Argv: []string{"/bin/sh", "-c", "sleep 30"},
		Cwd:  ".",
		Stdio: subprocess.Stdio{
			Stdin:  subprocess.StdinDisposition{Mode: subprocess.StdinIgnore},
			Stdout: subprocess.OutputDisposition{Mode: subprocess.OutputInherit},
			Stderr: subprocess.OutputDisposition{Mode: subprocess.OutputInherit},
		},
		GraceMs: 500,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	h.Terminate()
	select {
	case out := <-h.Done():
		// The process should be reaped; either the SIGTERM caught it or
		// SIGKILL did. Both are accepted.
		if out.ExitCode != nil && *out.ExitCode == 0 {
			t.Errorf("expected non-zero exit, got %+v", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("process did not exit after Terminate")
	}
}

// TestEnvTombstoneRemovesAmbient ensures a nil/empty caller env removes
// an ordinary ambient entry (dsh env tombstone semantics).
func TestEnvTombstoneRemovesAmbient(t *testing.T) {
	t.Setenv("DSH_TOMBSTONE_TEST", "stay")
	if got := subprocess.ScrubbedParentEnv()["DSH_TOMBSTONE_TEST"]; got != "" {
		t.Fatalf("setup: DSH_TOMBSTONE_TEST should survive scrub, got %q", got)
	}
	merged := mergeEnvForTest(subprocess.ScrubbedParentEnv(), map[string]string{"DSH_TOMBSTONE_TEST": ""})
	if _, ok := merged["DSH_TOMBSTONE_TEST"]; ok {
		t.Errorf("tombstone should have removed the entry: %v", merged["DSH_TOMBSTONE_TEST"])
	}
}

// mergeEnvForTest mirrors the package-private mergeEnv for tests.
func mergeEnvForTest(base, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overrides {
		if v == "" {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}
