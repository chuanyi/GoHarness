package cordis_test

// M4 core tests: Fiber.Update (identity-preserving restart), the Validate
// hook at mount and update, the internal/update waterfall (transform and
// veto), and the disposal publication of internal/plugin.

import (
	"errors"
	"strings"
	"testing"

	"gocordis/cordis"
)

// Update restarts the fiber with the new config, keeping its identity.
func TestUpdateRestartsWithNewConfig(t *testing.T) {
	ctx := cordis.New()
	var seen []any
	applies := 0
	f := mount(t, ctx, &cordis.Plugin{
		Name: "upd",
		Apply: func(ctx *cordis.Context, cfg any) error {
			applies++
			seen = append(seen, cfg)
			return nil
		},
	})
	if err := f.Update(map[string]any{"v": 2}); err != nil {
		t.Fatal(err)
	}
	if applies != 2 {
		t.Fatalf("applies = %d, want 2 (restart)", applies)
	}
	if len(seen) != 2 || seen[1].(map[string]any)["v"] != 2 {
		t.Fatalf("seen configs = %v, want [<nil> map[v:2]]", seen)
	}
	if f.State() != cordis.Active {
		t.Fatalf("state = %v, want active", f.State())
	}
}

// A rejected config never runs: mount fails, update keeps the old config.
func TestUpdateInvalidConfigRejected(t *testing.T) {
	ctx := cordis.New()
	valid := func(cfg any) error {
		if cfg != nil && cfg.(map[string]any)["bad"] == true {
			return errors.New("bad config")
		}
		return nil
	}
	applies := 0
	p := &cordis.Plugin{
		Name:     "validated",
		Validate: valid,
		Apply: func(ctx *cordis.Context, cfg any) error {
			applies++
			return nil
		},
	}
	// Invalid at mount: FAILED without running Apply.
	f1, err := ctx.Plugin(p, map[string]any{"bad": true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f1.Wait(); err == nil || !strings.Contains(err.Error(), "invalid config") {
		t.Fatalf("mount error = %v, want invalid config", err)
	}
	if f1.State() != cordis.Failed {
		t.Fatalf("state = %v, want failed", f1.State())
	}

	// Valid mount, invalid update: fiber keeps running with the old config.
	f2 := mount(t, ctx, p)
	if err := f2.Update(map[string]any{"bad": true}); err == nil {
		t.Fatal("invalid update must return an error")
	}
	if f2.State() != cordis.Active {
		t.Fatalf("state after rejected update = %v, want active", f2.State())
	}
	if err := f2.Update(map[string]any{"ok": true}); err != nil {
		t.Fatalf("valid update: %v", err)
	}
	if f2.State() != cordis.Active {
		t.Fatalf("state after valid update = %v, want active", f2.State())
	}
}

// The internal/update waterfall lets listeners transform or veto configs.
func TestInternalUpdateWaterfall(t *testing.T) {
	ctx := cordis.New()
	var applied any
	p := &cordis.Plugin{
		Name: "target",
		Apply: func(ctx *cordis.Context, cfg any) error {
			applied = cfg
			return nil
		},
	}
	f := mount(t, ctx, p)

	// Transform: the listener rewrites the config before the fallback.
	update := cordis.InternalUpdate
	if _, err := cordis.OnWaterfall(ctx, update, func(req *cordis.UpdateRequest, next func() (struct{}, error)) (struct{}, error) {
		req.Config = map[string]any{"from": "listener"}
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Update(map[string]any{"from": "caller"}); err != nil {
		t.Fatal(err)
	}
	if m, ok := applied.(map[string]any); !ok || m["from"] != "listener" {
		t.Fatalf("applied = %v, want the listener-transformed config", applied)
	}

	// Veto: returning without calling next blocks the update.
	if _, err := cordis.OnWaterfall(ctx, update, func(req *cordis.UpdateRequest, next func() (struct{}, error)) (struct{}, error) {
		return struct{}{}, errors.New("vetoed")
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Update(map[string]any{"blocked": true}); err == nil || !strings.Contains(err.Error(), "vetoed") {
		t.Fatalf("vetoed update error = %v, want vetoed", err)
	}
	if m, ok := applied.(map[string]any); !ok || m["from"] != "listener" {
		t.Fatalf("config changed despite the veto: %v", applied)
	}
}

// Disposal republishes internal/plugin with the fiber in the DISPOSED state
// (mount publications are PENDING), so observers can detect self-disposal.
func TestInternalPluginDisposalPublication(t *testing.T) {
	ctx := cordis.New()
	disposals := 0
	if _, err := ctx.OnRaw("internal/plugin", func(args ...any) {
		if args[0].(*cordis.Fiber).State() == cordis.Disposed {
			disposals++
		}
	}); err != nil {
		t.Fatal(err)
	}
	f := mount(t, ctx, &cordis.Plugin{Name: "target", Apply: func(ctx *cordis.Context, _ any) error { return nil }})
	if err := f.Dispose(); err != nil {
		t.Fatal(err)
	}
	if disposals != 1 {
		t.Fatalf("disposal publications = %d, want 1", disposals)
	}
}
