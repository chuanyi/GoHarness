package loader_test

// M4 acceptance tests L1-L10 (docs/00-core-design.md): YAML loading, id
// reconciliation with identity-preserving restarts, groups (both shapes),
// include + patches, the write-back loop (self-disable, config update) with
// atomic persistence, transactional name swaps, and unresolvable entries.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"
)

// fiberRecordingPlugin records the fiber of every Apply.
func fiberRecordingPlugin(applies *[]*cordis.Fiber) *cordis.Plugin {
	return &cordis.Plugin{
		Apply: func(ctx *cordis.Context, _ any) error {
			*applies = append(*applies, ctx.Fiber())
			return nil
		},
	}
}

func writeConfig(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readConfig(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// L1: a YAML tree mounts all its entries.
func TestL1YamlLoad(t *testing.T) {
	registry := loader.NewRegistry()
	var mounts [3]int
	for i, name := range []string{"a", "b", "c"} {
		m := &mounts[i]
		registry.Register(name, counterPlugin(m, new(int)))
	}
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	path := writeConfig(t, dir, "cordis.yml", `
- id: a
  name: a
- id: b
  name: b
- id: c
  name: c
`)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	for i, m := range mounts {
		if m != 1 {
			t.Fatalf("entry %d mounted %d times, want 1", i, m)
		}
	}
}

// L2: reconciliation keeps identities — a config change restarts the same
// fiber; unchanged entries are untouched.
func TestL2ReconcileKeepsIdentity(t *testing.T) {
	registry := loader.NewRegistry()
	var appliesA, appliesB []*cordis.Fiber
	registry.Register("a", fiberRecordingPlugin(&appliesA))
	registry.Register("b", fiberRecordingPlugin(&appliesB))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)

	must := func(entries []loader.Entry) {
		t.Helper()
		if err := l.Reconcile(entries); err != nil {
			t.Fatal(err)
		}
	}
	cfg1 := map[string]any{"v": 1}
	cfg2 := map[string]any{"v": 2}
	must([]loader.Entry{{ID: "1", Name: "a", Config: cfg1}, {ID: "2", Name: "b"}})
	if len(appliesA) != 1 || len(appliesB) != 1 {
		t.Fatalf("initial applies = %d/%d, want 1/1", len(appliesA), len(appliesB))
	}

	// Identical config: nothing restarts.
	must([]loader.Entry{{ID: "1", Name: "a", Config: cfg1}, {ID: "2", Name: "b"}})
	if len(appliesA) != 1 || len(appliesB) != 1 {
		t.Fatalf("identical reconcile restarted: %d/%d, want 1/1", len(appliesA), len(appliesB))
	}

	// Config change on a: restart with the SAME fiber; b untouched.
	must([]loader.Entry{{ID: "1", Name: "a", Config: cfg2}, {ID: "2", Name: "b"}})
	if len(appliesA) != 2 || len(appliesB) != 1 {
		t.Fatalf("after config change: %d/%d, want 2/1", len(appliesA), len(appliesB))
	}
	if appliesA[0] != appliesA[1] {
		t.Fatal("config change must restart the same fiber (identity preserved)")
	}
}

// L3: id-less entries are always removed and re-added.
func TestL3NoIDAlwaysRemounts(t *testing.T) {
	registry := loader.NewRegistry()
	mounts := 0
	registry.Register("x", counterPlugin(&mounts, new(int)))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	for range 2 {
		if err := l.Reconcile([]loader.Entry{{Name: "x"}}); err != nil {
			t.Fatal(err)
		}
	}
	if mounts != 2 {
		t.Fatalf("mounts = %d, want 2 (id-less entries never reconcile)", mounts)
	}
}

// L4: disabling a provider cascades into its consumers and back.
func TestL4DisabledToggleCascades(t *testing.T) {
	registry := loader.NewRegistry()
	applies, cleanups := 0, 0
	registry.Register("consumer", &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"foo"},
		Apply: func(ctx *cordis.Context, _ any) error {
			applies++
			return ctx.Effect(func() (func() error, error) {
				return func() error { cleanups++; return nil }, nil
			})
		},
	})
	registry.Register("provider", &cordis.Plugin{
		Name: "provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", 1, nil)
			return err
		},
	})
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	consumer := loader.Entry{ID: "c", Name: "consumer"}
	provider := loader.Entry{ID: "p", Name: "provider"}
	must := func(entries []loader.Entry) {
		t.Helper()
		if err := l.Reconcile(entries); err != nil {
			t.Fatal(err)
		}
	}
	must([]loader.Entry{consumer, provider})
	if applies != 1 || cleanups != 0 {
		t.Fatalf("after load: applies/cleanups = %d/%d, want 1/0", applies, cleanups)
	}
	must([]loader.Entry{consumer, {ID: "p", Name: "provider", Disabled: true}})
	if cleanups != 1 {
		t.Fatalf("after disable: cleanups = %d, want 1 (cascade)", cleanups)
	}
	must([]loader.Entry{consumer, provider})
	if applies != 2 {
		t.Fatalf("after re-enable: applies = %d, want 2", applies)
	}
}

// L5: nested groups mount and unmount as a unit — using the upstream
// `config:` list shape.
func TestL5GroupNestingUpstreamShape(t *testing.T) {
	registry := loader.NewRegistry()
	mounts, cleanups := 0, 0
	registry.Register("leaf", counterPlugin(&mounts, &cleanups))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	path := writeConfig(t, dir, "cordis.yml", `
- id: g
  group: true
  config:
    - id: c1
      name: leaf
    - id: c2
      name: leaf
      disabled: true
`)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	if mounts != 1 {
		t.Fatalf("group mounts = %d, want 1 (disabled child skipped)", mounts)
	}
	// Removing the group tears the subtree down.
	if err := l.Reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if cleanups != 1 {
		t.Fatalf("group removal cleanups = %d, want 1", cleanups)
	}
}

// L6: include + patches — the patch disables an included entry.
func TestL6IncludeWithPatches(t *testing.T) {
	registry := loader.NewRegistry()
	mounts := 0
	registry.Register("leaf", counterPlugin(&mounts, new(int)))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	writeConfig(t, dir, "extra.yml", `
- id: inner
  name: leaf
- id: outer
  name: leaf
`)
	main := writeConfig(t, dir, "cordis.yml", `
- id: inc
  include: extra.yml
  patches:
    - id: inner
      disabled: true
`)
	if err := l.LoadFile(main); err != nil {
		t.Fatal(err)
	}
	if mounts != 1 {
		t.Fatalf("include mounts = %d, want 1 (inner disabled by patch)", mounts)
	}
}

// L7: a plugin disposing itself marks its entry disabled and persists it
// via an atomic write.
func TestL7SelfDisableWriteBack(t *testing.T) {
	registry := loader.NewRegistry()
	registry.Register("sd", &cordis.Plugin{
		Name: "sd",
		Apply: func(ctx *cordis.Context, _ any) error {
			ctx.Fiber().Dispose()
			return nil
		},
	})
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	path := writeConfig(t, dir, "cordis.yml", `
- id: sd
  name: sd
`)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	content := readConfig(t, path)
	if !strings.Contains(content, "disabled: true") {
		t.Fatalf("config not written back, content:\n%s", content)
	}
	// Atomic write: no temp files left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

// L8: a config change restarts the fiber through the internal/update
// waterfall, and the write-back persists the new config atomically.
func TestL8ConfigUpdateWriteBack(t *testing.T) {
	registry := loader.NewRegistry()
	registry.Register("upd", &cordis.Plugin{
		Name:  "upd",
		Apply: func(ctx *cordis.Context, _ any) error { return nil },
	})
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	path := writeConfig(t, dir, "cordis.yml", `
- id: u
  name: upd
  config:
    v: 1
`)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}

	// An observer proves the internal/update chain ran; the reconcile's
	// config change goes through Fiber.Update, which the loader's listener
	// then persists.
	updateHits := 0
	if _, err := cordis.OnWaterfall(ctx, cordis.InternalUpdate, func(req *cordis.UpdateRequest, next func() (struct{}, error)) (struct{}, error) {
		updateHits++
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.Reconcile([]loader.Entry{{ID: "u", Name: "upd", Config: map[string]any{"v": 2}}}); err != nil {
		t.Fatal(err)
	}
	if updateHits != 1 {
		t.Fatalf("internal/update hits = %d, want 1", updateHits)
	}
	content := readConfig(t, path)
	if !strings.Contains(content, "v: 2") {
		t.Fatalf("config update not persisted, content:\n%s", content)
	}
	// Atomic write: no temp files left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

// L9: transactional name swap — a failing candidate restores the old
// plugin; a working candidate replaces it.
func TestL9TransactionalNameSwap(t *testing.T) {
	registry := loader.NewRegistry()
	mountsOld, cleanupsOld := 0, 0
	mountsNew := 0
	registry.Register("old", counterPlugin(&mountsOld, &cleanupsOld))
	registry.Register("new", counterPlugin(&mountsNew, new(int)))
	registry.Register("bad", &cordis.Plugin{
		Name: "bad",
		Apply: func(ctx *cordis.Context, _ any) error {
			return errors.New("boom")
		},
	})
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	must := func(entries []loader.Entry) {
		t.Helper()
		if err := l.Reconcile(entries); err != nil {
			t.Fatal(err)
		}
	}

	must([]loader.Entry{{ID: "x", Name: "old"}})
	if mountsOld != 1 {
		t.Fatalf("initial mounts = %d, want 1", mountsOld)
	}

	// Failing candidate: the old plugin is restored.
	must([]loader.Entry{{ID: "x", Name: "bad"}})
	if mountsOld != 2 {
		t.Fatalf("old mounts after failed swap = %d, want 2 (restored)", mountsOld)
	}
	if cleanupsOld != 1 {
		t.Fatalf("old cleanups after failed swap = %d, want 1 (torn down once)", cleanupsOld)
	}

	// Working candidate: the swap completes.
	must([]loader.Entry{{ID: "x", Name: "new"}})
	if mountsNew != 1 {
		t.Fatalf("new mounts = %d, want 1", mountsNew)
	}
	if cleanupsOld != 2 {
		t.Fatalf("old cleanups after successful swap = %d, want 2", cleanupsOld)
	}
}

// L10: an unresolvable entry is logged and skipped; the process continues.
func TestL10UnknownNameInYaml(t *testing.T) {
	registry := loader.NewRegistry()
	mounts := 0
	registry.Register("known", counterPlugin(&mounts, new(int)))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	dir := t.TempDir()
	path := writeConfig(t, dir, "cordis.yml", `
- id: u
  name: nope
- id: k
  name: known
`)
	if err := l.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	if mounts != 1 {
		t.Fatalf("known mounts = %d, want 1 (unknown skipped, no crash)", mounts)
	}
	// The loader keeps going: a reconcile still works.
	if err := l.Reconcile([]loader.Entry{{ID: "k", Name: "known"}}); err != nil {
		t.Fatal(err)
	}
	if mounts != 1 {
		t.Fatalf("mounts after reconcile = %d, want 1", mounts)
	}
}
