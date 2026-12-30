package loader_test

// M5 config watcher tests: editing the main config reconciles by id, and
// editing an included file remounts its entry. Counters are atomic because
// the watcher goroutine drives the plugins while the test observes them.

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"
	"gocordis/loader"
)

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func atomicCounterPlugin(mounts, cleanups *atomic.Int32) *cordis.Plugin {
	return &cordis.Plugin{
		Apply: func(ctx *cordis.Context, _ any) error {
			mounts.Add(1)
			return ctx.Effect(func() (func() error, error) {
				return func() error { cleanups.Add(1); return nil }, nil
			})
		},
	}
}

// Editing the main config file reconciles the tree by id.
func TestWatchReloadsMainConfig(t *testing.T) {
	registry := loader.NewRegistry()
	var mountsA, cleanupsA, mountsC atomic.Int32
	registry.Register("a", atomicCounterPlugin(&mountsA, &cleanupsA))
	registry.Register("c", atomicCounterPlugin(&mountsC, &atomic.Int32{}))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	path := writeConfig(t, dir, "cordis.yml", `
- id: a
  name: a
`)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	w, err := l.Watch(loader.WatchOptions{Debounce: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if mountsA.Load() != 1 {
		t.Fatalf("initial mounts = %d, want 1", mountsA.Load())
	}

	// Rewrite: drop a, add c.
	if err := os.WriteFile(path, []byte(`
- id: c
  name: c
`), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "entry a removed and c mounted", func() bool {
		return cleanupsA.Load() == 1 && mountsC.Load() == 1
	})

	// A write-back (persist) reconciles to a no-op: the tree must survive.
	if err := os.WriteFile(path, []byte(`
- id: c
  name: c
`), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // debounce + reconcile
	if mountsC.Load() != 1 {
		t.Fatalf("mounts after identical rewrite = %d, want 1 (no-op reconcile)", mountsC.Load())
	}
}

// Editing an included file remounts its entry.
func TestWatchIncludeRemounts(t *testing.T) {
	registry := loader.NewRegistry()
	var mounts, cleanups atomic.Int32
	registry.Register("leaf", atomicCounterPlugin(&mounts, &cleanups))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	extra := writeConfig(t, dir, "extra.yml", `
- id: inner
  name: leaf
- id: outer
  name: leaf
`)
	main := writeConfig(t, dir, "cordis.yml", `
- id: inc
  include: extra.yml
`)
	if err := l.LoadFile(main); err != nil {
		t.Fatal(err)
	}
	w, err := l.Watch(loader.WatchOptions{Debounce: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if mounts.Load() != 2 {
		t.Fatalf("initial include mounts = %d, want 2", mounts.Load())
	}

	// Drop inner from the include: the entry remounts with one child.
	if err := os.WriteFile(extra, []byte(`
- id: outer
  name: leaf
`), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "include remounted with one child", func() bool {
		return cleanups.Load() == 2 && mounts.Load() == 3
	})
}
