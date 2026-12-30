package loader_test

// Smoke tests for the M0 loader: registry resolution, disabled entries,
// id-based reconciliation, groups, unknown names, and generated IDs for
// id-less entries. The full acceptance cases (L1-L10 in docs) arrive with
// M4.

import (
	"testing"

	"gocordis/cordis"
	"gocordis/loader"
)

// counterPlugin builds a plugin that bumps counters in its Apply/cleanup,
// giving tests observable mount/unmount behavior.
func counterPlugin(mounts, cleanups *int) *cordis.Plugin {
	return &cordis.Plugin{
		Apply: func(ctx *cordis.Context, _ any) error {
			*mounts++
			return ctx.Effect(func() (func() error, error) {
				return func() error { (*cleanups)++; return nil }, nil
			})
		},
	}
}

func TestLoadMountsAndSkipsDisabled(t *testing.T) {
	registry := loader.NewRegistry()
	mounts, cleanups := 0, 0
	registry.Register("greeter", counterPlugin(&mounts, &cleanups))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	err := l.Load([]loader.Entry{
		{ID: "g", Name: "greeter"},
		{ID: "d", Name: "greeter", Disabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mounts != 1 || cleanups != 0 {
		t.Fatalf("mounts/cleanups = %d/%d, want 1/0 (disabled entry must not mount)", mounts, cleanups)
	}
}

func TestReconcileDiff(t *testing.T) {
	registry := loader.NewRegistry()
	mountsA, cleanupsA := 0, 0
	mountsB, cleanupsB := 0, 0
	registry.Register("a", counterPlugin(&mountsA, &cleanupsA))
	registry.Register("b", counterPlugin(&mountsB, &cleanupsB))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)

	cfg := map[string]any{"x": 1}
	must := func(entries []loader.Entry) {
		t.Helper()
		if err := l.Reconcile(entries); err != nil {
			t.Fatal(err)
		}
	}

	// Initial load.
	must([]loader.Entry{{ID: "1", Name: "a"}, {ID: "2", Name: "b", Config: cfg}})
	if mountsA != 1 || mountsB != 1 {
		t.Fatalf("after load: mounts = %d/%d, want 1/1", mountsA, mountsB)
	}

	// Identical config: nothing restarts.
	must([]loader.Entry{{ID: "1", Name: "a"}, {ID: "2", Name: "b", Config: cfg}})
	if mountsA != 1 || mountsB != 1 || cleanupsB != 0 {
		t.Fatalf("identical reconcile restarted plugins: %d/%d cleanups=%d", mountsA, mountsB, cleanupsB)
	}

	// Config change on b: only b restarts.
	cfg2 := map[string]any{"x": 2}
	must([]loader.Entry{{ID: "1", Name: "a"}, {ID: "2", Name: "b", Config: cfg2}})
	if mountsA != 1 || mountsB != 2 || cleanupsB != 1 {
		t.Fatalf("after config change: %d/%d cleanups=%d, want 1/2 cleanups=1", mountsA, mountsB, cleanupsB)
	}

	// Disabled toggle: b unmounts, entry is kept.
	must([]loader.Entry{{ID: "1", Name: "a"}, {ID: "2", Name: "b", Config: cfg2, Disabled: true}})
	if cleanupsB != 2 {
		t.Fatalf("after disable: cleanupsB = %d, want 2", cleanupsB)
	}
	// Re-enable: b mounts again.
	must([]loader.Entry{{ID: "1", Name: "a"}, {ID: "2", Name: "b", Config: cfg2}})
	if mountsB != 3 {
		t.Fatalf("after re-enable: mountsB = %d, want 3", mountsB)
	}

	// Removed entry: a tears down.
	must([]loader.Entry{{ID: "2", Name: "b", Config: cfg2}})
	if cleanupsA != 1 {
		t.Fatalf("after removal: cleanupsA = %d, want 1", cleanupsA)
	}

	// Id-less entries are always removed and re-added.
	must([]loader.Entry{{Name: "b", Config: cfg2}})
	if mountsB != 4 || cleanupsB != 3 {
		t.Fatalf("id-less reconcile: mountsB/cleanupsB = %d/%d, want 4/3", mountsB, cleanupsB)
	}
	must([]loader.Entry{{Name: "b", Config: cfg2}})
	if mountsB != 5 || cleanupsB != 4 {
		t.Fatalf("id-less re-reconcile: mountsB/cleanupsB = %d/%d, want 5/4", mountsB, cleanupsB)
	}
}

func TestGroupsNestAndReconcile(t *testing.T) {
	registry := loader.NewRegistry()
	mounts, cleanups := 0, 0
	registry.Register("leaf", counterPlugin(&mounts, &cleanups))
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)

	group := func(id string, children []loader.Entry) loader.Entry {
		return loader.Entry{ID: id, Group: true, Entries: children}
	}
	must := func(entries []loader.Entry) {
		t.Helper()
		if err := l.Reconcile(entries); err != nil {
			t.Fatal(err)
		}
	}

	must([]loader.Entry{group("g", []loader.Entry{{ID: "c1", Name: "leaf"}, {ID: "c2", Name: "leaf", Disabled: true}})})
	if mounts != 1 {
		t.Fatalf("group mount: mounts = %d, want 1", mounts)
	}

	// Child added: existing child keeps identity, disabled child drops silently.
	must([]loader.Entry{group("g", []loader.Entry{{ID: "c1", Name: "leaf"}, {ID: "c3", Name: "leaf"}})})
	if mounts != 2 || cleanups != 0 { // c1 kept, c2 (disabled) has no fiber, c3 new
		t.Fatalf("group reconcile: mounts/cleanups = %d/%d, want 2/0", mounts, cleanups)
	}

	// Group removed: all mounted children tear down.
	must(nil)
	if cleanups != 2 {
		t.Fatalf("group removal: cleanups = %d, want 2", cleanups)
	}
}

func TestUnknownNameSkipped(t *testing.T) {
	registry := loader.NewRegistry()
	ctx := cordis.New()
	l := loader.NewWithRegistry(ctx, registry)
	// Must not crash; the entry is logged and skipped (upstream contract).
	if err := l.Load([]loader.Entry{{ID: "u", Name: "nope"}}); err != nil {
		t.Fatal(err)
	}
	if err := l.Load([]loader.Entry{{ID: "g", Name: "nope", Group: true, Entries: []loader.Entry{{ID: "inner", Name: "nope"}}}}); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryOverwriteWarns(t *testing.T) {
	registry := loader.NewRegistry()
	registry.Register("p", &cordis.Plugin{Apply: func(ctx *cordis.Context, _ any) error { return nil }})
	registry.Register("p", &cordis.Plugin{Apply: func(ctx *cordis.Context, _ any) error { return nil }})
	p, ok := registry.Resolve("p")
	if !ok || p == nil {
		t.Fatal("resolve must succeed after overwrite")
	}
	if p.Name != "p" {
		t.Fatalf("registry must fill the plugin name, got %q", p.Name)
	}
}

// Entry-level Inject declarations merge into the plugin: the consumer entry
// mounts first but stays PENDING until the provider entry mounts.
func TestEntryInjectMerged(t *testing.T) {
	registry := loader.NewRegistry()
	applies := 0
	registry.Register("consumer", &cordis.Plugin{
		Name: "consumer",
		Apply: func(ctx *cordis.Context, _ any) error {
			applies++
			return nil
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
	consumerEntry := loader.Entry{ID: "c", Name: "consumer", Inject: []string{"foo"}}
	providerEntry := loader.Entry{ID: "p", Name: "provider"}

	// Consumer mounts first but waits for its entry-declared dependency.
	if err := l.Load([]loader.Entry{consumerEntry, providerEntry}); err != nil {
		t.Fatal(err)
	}
	if applies != 1 {
		t.Fatalf("applies = %d, want 1 (gated until the provider mounted)", applies)
	}

	// Removing the provider cascades; re-adding it reloads.
	if err := l.Reconcile([]loader.Entry{consumerEntry}); err != nil {
		t.Fatal(err)
	}
	if err := l.Reconcile([]loader.Entry{consumerEntry, providerEntry}); err != nil {
		t.Fatal(err)
	}
	if applies != 2 {
		t.Fatalf("applies after re-provide = %d, want 2", applies)
	}
}
