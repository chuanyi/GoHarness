package tuihost

import (
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// When <home>/logs/tui.log cannot be opened, RedirectLogs must still move
// logging off the console (a temp file), and report why.
func TestRedirectLogsFallsBackWhenLogDirUnusable(t *testing.T) {
	prevSlog, prevLog, prevErr := slog.Default(), log.Writer(), os.Stderr
	t.Cleanup(func() { slog.SetDefault(prevSlog); log.SetOutput(prevLog); os.Stderr = prevErr })

	home := t.TempDir()
	// A regular file where the logs directory should be: MkdirAll fails.
	if err := os.WriteFile(filepath.Join(home, "logs"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path, closeLog, err := RedirectLogs(home)
	if err == nil {
		t.Fatal("want an error explaining the fallback")
	}
	if path == "" || strings.HasPrefix(path, home) {
		t.Fatalf("want a temp fallback file, got %q", path)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if os.Stderr == prevErr {
		t.Fatal("os.Stderr still points at the console")
	}
	slog.Error("session checkpoint failed", "session", "s1")
	log.Print("std logger line")
	closeLog()
	if os.Stderr != prevErr {
		t.Fatal("closer did not restore os.Stderr")
	}
	b, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, want := range []string{"session checkpoint failed", "std logger line"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("fallback log missing %q:\n%s", want, b)
		}
	}
}

func TestAttachLogDoesNotTouchHome(t *testing.T) {
	prevSlog, prevLog, prevErr := slog.Default(), log.Writer(), os.Stderr
	t.Cleanup(func() { slog.SetDefault(prevSlog); log.SetOutput(prevLog); os.Stderr = prevErr })
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("GOHARNESS_HOME", dir)
	path, closeLog, err := RedirectLogs("")
	closeLog()
	if path != "" {
		defer os.Remove(path)
	}
	if err != nil || path == "" {
		t.Fatalf("temporary log %q: %v", path, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); !os.IsNotExist(err) {
		t.Fatalf("unexpected shared logs: %v", err)
	}
}
