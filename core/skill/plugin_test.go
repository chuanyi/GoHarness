// Wire + behavior tests for the skill registry.
package skill_test

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/skill"
)

type fakeProvider struct {
	name     string
	entries  []skill.Definition
	override bool
	rank     int
}

func (f *fakeProvider) ProviderName() string { return f.name }
func (f *fakeProvider) List() []skill.Definition {
	return f.entries
}
func (f *fakeProvider) Rank() int { return f.rank }

func mountRegistry(t *testing.T) (*cordis.Context, *skill.Registry) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(skill.Plugin(), nil); err != nil {
		t.Fatalf("mount: %v", err)
	}
	reg, ok := cordis.GetAs[*skill.Registry](ctx, skill.ServiceName)
	if !ok {
		t.Fatal("registry not provided")
	}
	return ctx, reg
}

// TestEmptyRegistryReturnsNothing ensures the empty state is empty.
func TestEmptyRegistryReturnsNothing(t *testing.T) {
	_, reg := mountRegistry(t)
	if got := reg.List(); len(got) != 0 {
		t.Errorf("empty list: %+v", got)
	}
}

// TestRegisterAndList verifies single-provider catalog merging.
func TestRegisterAndList(t *testing.T) {
	_, reg := mountRegistry(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "alpha", Description: "first"}, Content: "body-a"},
			{Summary: skill.Summary{Name: "beta", Description: "second"}, Content: "body-b"},
		},
	})
	list := reg.List()
	if len(list) != 2 || list[0].Name != "alpha" || list[1].Name != "beta" {
		t.Errorf("list order/content: %+v", list)
	}
}

// TestLastProviderWinsOnDuplicate ensures the LIFO semantics.
func TestLastProviderWinsOnDuplicate(t *testing.T) {
	_, reg := mountRegistry(t)
	reg.Register(&fakeProvider{
		name: "first",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "shared", Description: "from-first"}, Content: "first-body"},
		},
	})
	reg.Register(&fakeProvider{
		name: "second",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "shared", Description: "from-second"}, Content: "second-body"},
		},
	})
	def, err := reg.Get("shared")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if def.Description != "from-second" || def.Content != "second-body" {
		t.Errorf("last provider should win: %+v", def)
	}
}

// TestGetUnknownReturnsErrUnknown.
func TestGetUnknownReturnsErrUnknown(t *testing.T) {
	_, reg := mountRegistry(t)
	_, err := reg.Get("absent")
	if err != skill.ErrUnknown {
		t.Errorf("expected ErrUnknown, got %v", err)
	}
}

// ─── S2-5 surface: skills/change event + Snapshot() per-provider view ───

// TestSnapshotEmpty covers the empty-registry case.
func TestSnapshotEmpty(t *testing.T) {
	_, reg := mountRegistry(t)
	snap := reg.Snapshot()
	if snap.TotalCount != 0 || len(snap.Providers) != 0 {
		t.Errorf("empty snapshot: %+v", snap)
	}
}

// TestSnapshotPerProviderAlphabetical verifies each provider's bucket
// is alphabetized and totals match the providers' contributions.
func TestSnapshotPerProviderAlphabetical(t *testing.T) {
	_, reg := mountRegistry(t)
	reg.Register(&fakeProvider{
		name: "filesystem",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "zebra"}, Content: "z"},
			{Summary: skill.Summary{Name: "alpha"}, Content: "a"},
		},
	})
	reg.Register(&fakeProvider{
		name: "badge",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "middle"}, Content: "m"},
		},
	})
	snap := reg.Snapshot()
	if snap.TotalCount != 3 {
		t.Errorf("total = %d, want 3", snap.TotalCount)
	}
	fs := snap.Providers["filesystem"]
	if len(fs) != 2 || fs[0].Name != "alpha" || fs[1].Name != "zebra" {
		t.Errorf("filesystem bucket not alphabetical: %+v", fs)
	}
	bg := snap.Providers["badge"]
	if len(bg) != 1 || bg[0].Name != "middle" {
		t.Errorf("badge bucket wrong: %+v", bg)
	}
}

// TestChangeEventFiresOnRegister covers the skills/change emit. The
// listener counts fires; one Register call should produce one fire.
func TestChangeEventFiresOnRegister(t *testing.T) {
	ctx, reg := mountRegistry(t)
	var count int
	if _, err := cordis.On(ctx, skill.ChangeEvent, func(_ struct{}) {
		count++
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "x"}, Content: ""},
		},
	})
	if count != 1 {
		t.Errorf("expected 1 change emit, got %d", count)
	}
}

// TestChangeEventFiresOncePerRegister — two Register calls in sequence
// (no debounce) produce two fires. Watcher-side debounce is the
// caller's responsibility.
func TestChangeEventFiresOncePerRegister(t *testing.T) {
	ctx, reg := mountRegistry(t)
	var count int
	cordis.On(ctx, skill.ChangeEvent, func(_ struct{}) { count++ })
	reg.Register(&fakeProvider{name: "a", entries: nil})
	reg.Register(&fakeProvider{name: "b", entries: nil})
	if count != 2 {
		t.Errorf("expected 2 emits, got %d", count)
	}
}

// TestChangeEventNameIsPinned — wire contract: the event name is
// literally "skills/change" so the dsh / front-end dsh-client-ui-skill
// and any future watcher can subscribe by name.
func TestChangeEventNameIsPinned(t *testing.T) {
	if skill.ChangeEvent.Name() != "skills/change" {
		t.Errorf("event name drift: %q", skill.ChangeEvent.Name())
	}
}

// TestChangeEventSilentWithoutBindContext — when the registry is
// constructed outside the cordis plugin path (BindContext never
// called), Register must not panic. Used by tests that wire the
// registry directly.
func TestChangeEventSilentWithoutBindContext(t *testing.T) {
	reg := skill.NewRegistry() // no BindContext
	// must not panic
	reg.Register(&fakeProvider{name: "x", entries: nil})
}

// TestSnapshotMergedMatchesList — the merged view (List) and the sum
// of per-provider summaries (snapshot total) agree.
func TestSnapshotMergedMatchesList(t *testing.T) {
	_, reg := mountRegistry(t)
	reg.Register(&fakeProvider{
		name: "fs",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "a"}, Content: "a"},
			{Summary: skill.Summary{Name: "b"}, Content: "b"},
		},
	})
	reg.Register(&fakeProvider{
		name: "extras",
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "c"}, Content: "c"},
		},
	})
	list := reg.List()
	snap := reg.Snapshot()
	if len(list) != snap.TotalCount {
		t.Errorf("list count %d != snapshot total %d", len(list), snap.TotalCount)
	}
}

// ─── S2-6 surface: rank-based precedence ───

// TestRankOverridesLIFO — a higher-rank entry wins regardless of
// registration order. Register the lower-rank one LAST so a
// last-wins reading would have picked it; the rank check must still
// favor the higher-rank provider.
func TestRankOverridesLIFO(t *testing.T) {
	_, reg := mountRegistry(t)
	// higher-rank registered first
	reg.Register(&fakeProvider{
		name: "project",
		rank: 10,
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "shared", Description: "from-project"}, Content: "project-body"},
		},
	})
	// lower-rank registered last (would win under LIFO alone)
	reg.Register(&fakeProvider{
		name: "user",
		rank: 0,
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "shared", Description: "from-user"}, Content: "user-body"},
		},
	})
	def, err := reg.Get("shared")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if def.Description != "from-project" || def.Content != "project-body" {
		t.Errorf("higher-rank provider should win: %+v", def)
	}
}

// TestRankEqualKeepsLIFO — within the same rank, registration order
// is the tiebreaker (LIFO: last registered wins).
func TestRankEqualKeepsLIFO(t *testing.T) {
	_, reg := mountRegistry(t)
	reg.Register(&fakeProvider{
		name: "first",
		rank: 5,
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "shared", Description: "from-first"}, Content: "first-body"},
		},
	})
	reg.Register(&fakeProvider{
		name: "second",
		rank: 5,
		entries: []skill.Definition{
			{Summary: skill.Summary{Name: "shared", Description: "from-second"}, Content: "second-body"},
		},
	})
	def, _ := reg.Get("shared")
	if def.Description != "from-second" {
		t.Errorf("LIFO should win within equal rank: %+v", def)
	}
}

// TestRankZeroLosesToAnyPositive — default LocalProvider rank 0 must
// be eclipsed by any project root rank > 0.
func TestRankZeroLosesToAnyPositive(t *testing.T) {
	_, reg := mountRegistry(t)
	reg.Register(&fakeProvider{name: "user", rank: 0, entries: []skill.Definition{
		{Summary: skill.Summary{Name: "x", Description: "user"}, Content: "u"},
	}})
	reg.Register(&fakeProvider{name: "project", rank: 1, entries: []skill.Definition{
		{Summary: skill.Summary{Name: "x", Description: "project"}, Content: "p"},
	}})
	def, _ := reg.Get("x")
	if def.Description != "project" {
		t.Errorf("rank 0 must lose to rank 1: %+v", def)
	}
}
