package cordis_test

// Acceptance tests for the M1 services layer, corresponding to cases S1-S13
// in docs/00-core-design.md, plus the registry contract (#9). All tests must
// pass under -race.

import (
	"strings"
	"testing"

	"gocordis/cordis"
)

type fooValue struct{ id int }

// S1-S4: the reactive injection lifecycle.
func TestInjectionLifecycle(t *testing.T) {
	ctx := cordis.New()
	applies, cleanups := 0, 0
	consumer := &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"foo"},
		Apply: func(ctx *cordis.Context, _ any) error {
			applies++
			return ctx.Effect(func() (func() error, error) {
				return func() error { cleanups++; return nil }, nil
			})
		},
	}
	provider := &cordis.Plugin{
		Name: "provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 1}, nil)
			return err
		},
	}

	// S1: the consumer stays PENDING while its dependency is missing.
	cf, err := ctx.Plugin(consumer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cf.Wait(); err != nil {
		t.Fatalf("pending fiber must not report an error: %v", err)
	}
	if cf.State() != cordis.Pending {
		t.Fatalf("state = %v, want pending", cf.State())
	}
	if applies != 0 {
		t.Fatalf("apply ran %d times before the dependency appeared, want 0", applies)
	}

	// S2: providing the service activates the consumer exactly once.
	if _, err := ctx.Plugin(provider, nil); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Active || applies != 1 {
		t.Fatalf("state/applies = %v/%d, want active/1", cf.State(), applies)
	}

	// S3: removing the service cascades the unload (registrations revoked).
	providers, _ := ctx.Registry().Get(provider)
	if err := providers.Fibers[0].Dispose(); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Pending || cleanups != 1 {
		t.Fatalf("state/cleanups after provider removal = %v/%d, want pending/1", cf.State(), cleanups)
	}

	// S4: providing it again reloads the consumer.
	if _, err := ctx.Plugin(provider, nil); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Active || applies != 2 {
		t.Fatalf("state/applies after re-provide = %v/%d, want active/2", cf.State(), applies)
	}
}

// S5: providing twice in one scope is an error naming the first provider.
func TestS5DuplicateProvideRejected(t *testing.T) {
	ctx := cordis.New()
	var err2 error
	first := &cordis.Plugin{
		Name: "first",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 1}, nil)
			return err
		},
	}
	second := &cordis.Plugin{
		Name: "second",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err2 = ctx.Provide("foo", fooValue{id: 2}, nil)
			return nil
		},
	}
	if _, err := ctx.Plugin(first, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(second, nil); err != nil {
		t.Fatal(err)
	}
	if err2 == nil || !strings.Contains(err2.Error(), "foo") || !strings.Contains(err2.Error(), "first") {
		t.Fatalf("duplicate provide error = %v, want it to name the service and the first provider", err2)
	}
}

// S6: a placeholder provide declares the slot; Set fills it later.
func TestS6ProvideThenSet(t *testing.T) {
	ctx := cordis.New()
	applies := 0
	consumer := &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"foo"},
		Apply: func(ctx *cordis.Context, _ any) error {
			applies++
			return nil
		},
	}
	var setErr error
	provider := &cordis.Plugin{
		Name: "provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			if _, err := ctx.Provide("foo", nil, nil); err != nil {
				return err
			}
			setErr = ctx.Set("foo", fooValue{id: 42})
			return nil
		},
	}
	_, err := ctx.Plugin(consumer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(provider, nil); err != nil {
		t.Fatal(err)
	}
	// The declared slot satisfies the gate even before Set.
	if applies != 1 {
		t.Fatalf("consumer applies = %d, want 1 (slot declaration satisfies inject)", applies)
	}
	if setErr != nil {
		t.Fatalf("Set: %v", setErr)
	}
	if v, ok := cordis.GetAs[fooValue](ctx, "foo"); !ok || v.id != 42 {
		t.Fatalf("Get after Set = %v/%v, want {42}/true", v, ok)
	}

	// Set from a different fiber is rejected.
	var foreignErr error
	foreign := &cordis.Plugin{
		Name: "foreign",
		Apply: func(ctx *cordis.Context, _ any) error {
			foreignErr = ctx.Set("foo", fooValue{id: 99})
			return nil
		},
	}
	if _, err := ctx.Plugin(foreign, nil); err != nil {
		t.Fatal(err)
	}
	if foreignErr == nil || !strings.Contains(foreignErr.Error(), "multiple fibers") {
		t.Fatalf("foreign Set error = %v, want multiple fibers", foreignErr)
	}
}

// S7: optional dependencies via Get without inject.
func TestS7OptionalDependency(t *testing.T) {
	ctx := cordis.New()
	var before, after bool
	probe := &cordis.Plugin{
		Name: "probe",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, before = ctx.Get("foo")
			return nil
		},
	}
	if _, err := ctx.Plugin(probe, nil); err != nil {
		t.Fatal(err)
	}
	if before {
		t.Fatal("Get must report false before the service exists")
	}
	provider := &cordis.Plugin{
		Name: "provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 7}, nil)
			return err
		},
	}
	if _, err := ctx.Plugin(provider, nil); err != nil {
		t.Fatal(err)
	}
	if v, ok := cordis.GetAs[fooValue](ctx, "foo"); !ok || v.id != 7 {
		_ = after
		t.Fatalf("Get after provide = %v/%v, want {7}/true", v, ok)
	}
}

// S8: the provide check predicate gates consumers.
func TestS8CheckPredicate(t *testing.T) {
	ctx := cordis.New()
	applies := 0
	consumer := &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"foo"},
		Apply: func(ctx *cordis.Context, _ any) error {
			applies++
			return nil
		},
	}
	unavailable := &cordis.Plugin{
		Name: "unavailable",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 1}, func() bool { return false })
			return err
		},
	}
	available := &cordis.Plugin{
		Name: "available",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 1}, func() bool { return true })
			return err
		},
	}
	cf, err := ctx.Plugin(consumer, nil)
	if err != nil {
		t.Fatal(err)
	}
	uf, err := ctx.Plugin(unavailable, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Pending || applies != 0 {
		t.Fatalf("state/applies with failing check = %v/%d, want pending/0", cf.State(), applies)
	}
	if err := uf.Dispose(); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(available, nil); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Active || applies != 1 {
		t.Fatalf("state/applies with passing check = %v/%d, want active/1", cf.State(), applies)
	}
}

// S9: isolation gives a subtree its own instance of a service.
func TestS9IsolateVisibility(t *testing.T) {
	ctx := cordis.New()
	inner := &cordis.Plugin{
		Name: "inner-provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 2}, nil)
			return err
		},
	}
	var rootSees, innerSees fooValue
	outer := &cordis.Plugin{
		Name: "outer",
		Apply: func(ctx *cordis.Context, _ any) error {
			if _, err := ctx.Provide("foo", fooValue{id: 1}, nil); err != nil {
				return err
			}
			iso := ctx.Isolate("foo")
			if _, err := iso.Plugin(inner, nil); err != nil {
				return err
			}
			reader := &cordis.Plugin{
				Name: "inner-reader",
				Apply: func(ctx *cordis.Context, _ any) error {
					innerSees, _ = cordis.GetAs[fooValue](ctx, "foo")
					return nil
				},
			}
			_, err := iso.Plugin(reader, nil)
			if err != nil {
				return err
			}
			rootSees, _ = cordis.GetAs[fooValue](ctx, "foo")
			return nil
		},
	}
	if _, err := ctx.Plugin(outer, nil); err != nil {
		t.Fatal(err)
	}
	if rootSees.id != 1 {
		t.Fatalf("root sees foo id = %d, want 1", rootSees.id)
	}
	if innerSees.id != 2 {
		t.Fatalf("isolated subtree sees foo id = %d, want 2", innerSees.id)
	}
}

// S10: subtrees sharing an isolate label share one scope.
func TestS10IsolateSharedLabel(t *testing.T) {
	ctx := cordis.New()
	var seen fooValue
	var ok bool
	outer := &cordis.Plugin{
		Name: "outer",
		Apply: func(ctx *cordis.Context, _ any) error {
			isoA := ctx.IsolateShared("foo", "shared")
			isoB := ctx.IsolateShared("foo", "shared")
			provider := &cordis.Plugin{
				Name: "provider",
				Apply: func(ctx *cordis.Context, _ any) error {
					_, err := ctx.Provide("foo", fooValue{id: 5}, nil)
					return err
				},
			}
			reader := &cordis.Plugin{
				Name: "reader",
				Apply: func(ctx *cordis.Context, _ any) error {
					seen, ok = cordis.GetAs[fooValue](ctx, "foo")
					return nil
				},
			}
			if _, err := isoA.Plugin(provider, nil); err != nil {
				return err
			}
			_, err := isoB.Plugin(reader, nil)
			return err
		},
	}
	if _, err := ctx.Plugin(outer, nil); err != nil {
		t.Fatal(err)
	}
	if !ok || seen.id != 5 {
		t.Fatalf("shared label resolve = %v/%v, want {5}/true", seen, ok)
	}
}

// S11: events can be confined to an isolated subtree.
func TestS11ScopedEmit(t *testing.T) {
	ctx := cordis.New()
	pingEvent := cordis.NewEmitEvent[struct{}]("s11/ping")
	rootHits, innerHits := 0, 0
	if _, err := cordis.On(ctx, pingEvent, func(struct{}) { rootHits++ }); err != nil {
		t.Fatal(err)
	}
	outer := &cordis.Plugin{
		Name: "outer",
		Apply: func(ctx *cordis.Context, _ any) error {
			iso := ctx.Isolate("foo")
			inner := &cordis.Plugin{
				Name: "inner",
				Apply: func(ctx *cordis.Context, _ any) error {
					if _, err := cordis.On(ctx, pingEvent, func(struct{}) { innerHits++ }); err != nil {
						return err
					}
					cordis.EmitScoped(ctx, pingEvent, ctx.ScopeFilter("foo"), struct{}{})
					return nil
				},
			}
			_, err := iso.Plugin(inner, nil)
			return err
		},
	}
	if _, err := ctx.Plugin(outer, nil); err != nil {
		t.Fatal(err)
	}
	if innerHits != 1 {
		t.Fatalf("inner listener hits = %d, want 1", innerHits)
	}
	if rootHits != 0 {
		t.Fatalf("root listener must not receive scoped events, got %d hits", rootHits)
	}
}

// S12: intercept config chains merge from root to leaf.
func TestS12InterceptConfigMerge(t *testing.T) {
	ctx := cordis.New()
	sub := ctx.Intercept("greeter", map[string]any{"a": 1, "only-base": true})
	leaf := sub.Intercept("greeter", map[string]any{"a": 9, "b": 2})
	var subCfg, leafCfg, layeredCfg any
	reader := func(name string, target *any) *cordis.Plugin {
		return &cordis.Plugin{
			Name: name,
			Apply: func(ctx *cordis.Context, _ any) error {
				*target = ctx.ResolveConfig("greeter", nil, nil)
				return nil
			},
		}
	}
	if _, err := sub.Plugin(reader("sub-reader", &subCfg), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Plugin(reader("leaf-reader", &leafCfg), nil); err != nil {
		t.Fatal(err)
	}
	layer := &cordis.Plugin{
		Name: "layer-reader",
		Apply: func(ctx *cordis.Context, _ any) error {
			layeredCfg = ctx.ResolveConfig("greeter",
				map[string]any{"base": 1},
				map[string]any{"a": 5, "head": true})
			return nil
		},
	}
	if _, err := leaf.Plugin(layer, nil); err != nil {
		t.Fatal(err)
	}

	if m := subCfg.(map[string]any); m["a"] != 1 || m["only-base"] != true {
		t.Fatalf("sub config = %v, want a=1 only-base=true", subCfg)
	}
	if m := leafCfg.(map[string]any); m["a"] != 9 || m["b"] != 2 || m["only-base"] != true {
		t.Fatalf("leaf config = %v, want a=9 (head wins) b=2 only-base=true", leafCfg)
	}
	if m := layeredCfg.(map[string]any); m["base"] != 1 || m["a"] != 5 || m["head"] != true {
		t.Fatalf("layered config = %v, want base=1 a=5 (head wins) head=true", layeredCfg)
	}
}

// S13: a consumer with a stashed service reference cannot keep using it —
// the dependency cascade revokes its registrations.
func TestS13NoStaleReference(t *testing.T) {
	ctx := cordis.New()
	var stashed any
	cleanups := 0
	consumer := &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"foo"},
		Apply: func(ctx *cordis.Context, _ any) error {
			stashed, _ = ctx.Get("foo")
			return ctx.Effect(func() (func() error, error) {
				return func() error { cleanups++; return nil }, nil
			})
		},
	}
	provider := &cordis.Plugin{
		Name: "provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", fooValue{id: 1}, nil)
			return err
		},
	}
	cf, err := ctx.Plugin(consumer, nil)
	if err != nil {
		t.Fatal(err)
	}
	pf, err := ctx.Plugin(provider, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stashed == nil {
		t.Fatal("consumer must have received the service")
	}
	if err := pf.Dispose(); err != nil {
		t.Fatal(err)
	}
	// The reference is stale but harmless: the consumer's own registrations
	// were revoked, so nothing can act on it.
	if cleanups != 1 || cf.State() != cordis.Pending {
		t.Fatalf("cleanups/state after cascade = %d/%v, want 1/pending", cleanups, cf.State())
	}
}

// Regression: a consumer with several dependencies recovers when only one
// of them is removed and re-provided — the resolved-dependency cache must
// survive the PENDING transition per name.
func TestMultiDependencyRecovery(t *testing.T) {
	ctx := cordis.New()
	applies := 0
	consumer := &cordis.Plugin{
		Name:   "consumer",
		Inject: []string{"foo", "bar"},
		Apply: func(ctx *cordis.Context, _ any) error {
			applies++
			return nil
		},
	}
	foo := &cordis.Plugin{
		Name: "foo",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", 1, nil)
			return err
		},
	}
	bar := &cordis.Plugin{
		Name: "bar",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("bar", 2, nil)
			return err
		},
	}
	cf, err := ctx.Plugin(consumer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(foo, nil); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Pending || applies != 0 {
		t.Fatalf("with only foo: state/applies = %v/%d, want pending/0", cf.State(), applies)
	}
	if _, err := ctx.Plugin(bar, nil); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Active || applies != 1 {
		t.Fatalf("with both: state/applies = %v/%d, want active/1", cf.State(), applies)
	}
	foos, _ := ctx.Registry().Get(foo)
	if err := foos.Fibers[0].Dispose(); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Pending {
		t.Fatalf("after foo removal: state = %v, want pending", cf.State())
	}
	if _, err := ctx.Plugin(foo, nil); err != nil {
		t.Fatal(err)
	}
	if cf.State() != cordis.Active || applies != 2 {
		t.Fatalf("after foo re-provide: state/applies = %v/%d, want active/2", cf.State(), applies)
	}
}

// Contract #9: mounting the same plugin twice shares one runtime; deleting
// the plugin disposes every fiber.
func TestRegistryDedup(t *testing.T) {
	ctx := cordis.New()
	p := &cordis.Plugin{Name: "dup", Apply: func(ctx *cordis.Context, _ any) error { return nil }}
	f1, err := ctx.Plugin(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := ctx.Plugin(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f1 == f2 {
		t.Fatal("two mounts must produce distinct fibers")
	}
	if size := ctx.Registry().Size(); size != 1 {
		t.Fatalf("registry size = %d, want 1 (dedup by plugin)", size)
	}
	rt, ok := ctx.Registry().Get(p)
	if !ok || len(rt.Fibers) != 2 {
		t.Fatalf("runtime = %v/%d fibers, want 2 fibers", ok, len(rt.Fibers))
	}
	if err := ctx.Registry().Delete(p); err != nil {
		t.Fatal(err)
	}
	if f1.State() != cordis.Disposed || f2.State() != cordis.Disposed {
		t.Fatalf("states after Delete = %v/%v, want disposed/disposed", f1.State(), f2.State())
	}
	if size := ctx.Registry().Size(); size != 0 {
		t.Fatalf("registry size after Delete = %d, want 0", size)
	}
}
