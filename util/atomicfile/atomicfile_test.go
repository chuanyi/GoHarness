package atomicfile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWriteFileReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	for _, want := range []string{"one", "two"} {
		if err := WriteFile(path, []byte(want)); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != want {
			t.Fatalf("content = %q, want %q", got, want)
		}
	}
}

// TestWriteFileWaitsOutOpenReader: on Windows a plain rename over a file
// another handle has open fails with "Access is denied" (seen as failed
// session checkpoints and unacknowledged schedule reminders); the write
// must succeed once the reader closes, and leave no temp file behind.
func TestWriteFileWaitsOutOpenReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.zst")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if err := os.Rename(writeTemp(t, dir), path); err == nil {
			t.Log("plain rename succeeded over an open reader; retry path not exercised")
		}
	}
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = reader.Close()
	}()
	if err := WriteFile(path, []byte("new")); err != nil {
		t.Fatalf("write with a briefly open reader: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Fatalf("content = %q", got)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "log.zst" && filepath.Ext(e.Name()) != ".plain" {
			t.Fatalf("leftover file %s", e.Name())
		}
	}
}

func writeTemp(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "probe.plain")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
