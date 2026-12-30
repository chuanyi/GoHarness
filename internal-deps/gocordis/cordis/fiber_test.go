package cordis_test

// Acceptance tests for the M0 core, corresponding to cases F1-F10 in
// docs/00-core-design.md. All tests must pass under -race.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"
)

// --- helpers ---

type logBuf struct {
	mu    sync.Mutex
	lines []string
}

func (b *logBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines = append(b.lines, string(p))
	return len(p), nil
}

func (b *logBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.lines, "")
}

// withLogs captures slog output for the duration of fn.
func withLogs(t *testing.T, fn func(logs *logBuf)) {
	t.Helper()
	buf := &logBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	defer slog.SetDefault(old)
	fn(buf)
}

func mount(t *testing.T, ctx *cordis.Context, p *cordis.Plugin) *cordis.Fiber {
	t.Helper()
	f, err := ctx.Plugin(p, nil)
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	return f
}

// --- basics ---

func TestRootContext(t *testing.T) {
	ctx := cordis.New()
	if ctx.Fiber().State() != cordis.Active {
		t.Fatalf("root fiber not active, got %v", ctx.Fiber().State())
	}
	if ctx.Root() != ctx {
		t.Fatal("Root() must return the context itself")
	}
	if ctx.Std() == nil {
		t.Fatal("Std() must return a non-nil context")
	}
}

func TestPluginMountActive(t *testing.T) {
	ctx := cordis.New()
	var gotConfig any
	f := mount(t, ctx, &cordis.Plugin{
		Name: "basic",
		Apply: func(ctx *cordis.Context, config any) error {
			gotConfig = config
			return nil
		},
	})
	if err := f.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if f.State() != cordis.Active {
		t.Fatalf("state = %v, want active", f.State())
	}
	if f.Name() != "basic" {
		t.Fatalf("name = %q, want basic", f.Name())
	}
	if gotConfig != nil {
		t.Fatalf("config = %v, want nil", gotConfig)
	}
}

// --- F1: dispose is idempotent ---

func TestF1DisposeIdempotent(t *testing.T) {
	ctx := cordis.New()
	calls := 0
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f1",
		Apply: func(ctx *cordis.Context, _ any) error {
			return ctx.Effect(func() (func() error, error) {
				return func() error { calls++; return nil }, nil
			})
		},
	})
	if err := f.Dispose(); err != nil {
		t.Fatalf("first dispose: %v", err)
	}
	if err := f.Dispose(); err != nil {
		t.Fatalf("second dispose: %v", err)
	}
	if calls != 1 {
		t.Fatalf("disposer ran %d times, want 1", calls)
	}
	if f.State() != cordis.Disposed {
		t.Fatalf("state = %v, want disposed", f.State())
	}
}

// --- F2: disposers run LIFO ---

func TestF2DisposeLIFO(t *testing.T) {
	ctx := cordis.New()
	var order []string
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f2",
		Apply: func(ctx *cordis.Context, _ any) error {
			for _, name := range []string{"A", "B", "C"} {
				name := name
				if err := ctx.Effect(func() (func() error, error) {
					return func() error { order = append(order, name); return nil }, nil
				}); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err := f.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	want := "C,B,A"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("disposal order = %q, want %q", got, want)
	}
}

// --- F3: async disposers run concurrently and all settle ---

func TestF3AsyncDisposersConcurrent(t *testing.T) {
	ctx := cordis.New()
	const n = 3
	var started atomic.Int32
	release := make(chan struct{})
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f3",
		Apply: func(ctx *cordis.Context, _ any) error {
			for range n {
				if err := ctx.EffectAsync(func() (func() error, error) {
					return func() error {
						started.Add(1)
						<-release
						return nil
					}, nil
				}); err != nil {
					return err
				}
			}
			return nil
		},
	})
	disposed := make(chan error, 1)
	go func() { disposed <- f.Dispose() }()
	// If disposers ran sequentially, only the first would start and we would
	// time out here.
	deadline := time.After(5 * time.Second)
	for started.Load() < n {
		select {
		case <-deadline:
			t.Fatalf("only %d/%d async disposers started", started.Load(), n)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	if err := <-disposed; err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if f.State() != cordis.Disposed {
		t.Fatalf("state = %v, want disposed", f.State())
	}
}

// --- F4: effect setup failure rolls the effect back ---

func TestF4EffectSetupFailureRollback(t *testing.T) {
	ctx := cordis.New()
	cleanups := 0
	setupErr := errors.New("boom")
	var gotErr error
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f4",
		Apply: func(ctx *cordis.Context, _ any) error {
			gotErr = ctx.Effect(func() (func() error, error) {
				return func() error { cleanups++; return nil }, setupErr
			})
			return nil
		},
	})
	if f.Wait() != nil {
		t.Fatalf("fiber should be active")
	}
	if !errors.Is(gotErr, setupErr) {
		t.Fatalf("Effect error = %v, want %v", gotErr, setupErr)
	}
	if cleanups != 1 {
		t.Fatalf("rollback cleanup ran %d times, want 1", cleanups)
	}
	if err := f.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if cleanups != 1 {
		t.Fatalf("cleanup ran again on unload: %d times, want 1", cleanups)
	}
}

// --- F4b: apply failure -> FAILED, disposers deferred until Dispose ---

func TestF4bApplyFailure(t *testing.T) {
	withLogs(t, func(logs *logBuf) {
		ctx := cordis.New()
		cleanups := 0
		f := mount(t, ctx, &cordis.Plugin{
			Name: "f4b",
			Apply: func(ctx *cordis.Context, _ any) error {
				for range 2 {
					if err := ctx.Effect(func() (func() error, error) {
						return func() error { cleanups++; return nil }, nil
					}); err != nil {
						return err
					}
				}
				return errors.New("boom")
			},
		})
		err := f.Wait()
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("Wait error = %v, want boom", err)
		}
		if f.State() != cordis.Failed {
			t.Fatalf("state = %v, want failed", f.State())
		}
		if cleanups != 0 {
			t.Fatalf("cleanups ran during failure: %d, want 0", cleanups)
		}
		if !strings.Contains(logs.String(), "plugin failed") {
			t.Fatalf("failure not logged, got: %q", logs.String())
		}
		if err := f.Dispose(); err != nil {
			t.Fatalf("dispose: %v", err)
		}
		if cleanups != 2 {
			t.Fatalf("cleanups on dispose = %d, want 2", cleanups)
		}
	})
}

// --- F5: registrations are rejected while unloading ---

func TestF5RegisterDuringUnloadRejected(t *testing.T) {
	ctx := cordis.New()
	lateEvent := cordis.NewEmitEvent[int]("f5/late")
	var onErr error
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f5",
		Apply: func(ctx *cordis.Context, _ any) error {
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					_, onErr = cordis.On(ctx, lateEvent, func(int) {})
					return nil
				}, nil
			})
		},
	})
	if err := f.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if !errors.Is(onErr, cordis.ErrInactive) {
		t.Fatalf("On during unload = %v, want ErrInactive", onErr)
	}
}

// --- F6: self-dispose during Apply ---

func TestF6SelfDisposeDuringApply(t *testing.T) {
	ctx := cordis.New()
	cleaned := false
	var afterDisposeErr error
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f6",
		Apply: func(ctx *cordis.Context, _ any) error {
			if err := ctx.Effect(func() (func() error, error) {
				return func() error { cleaned = true; return nil }, nil
			}); err != nil {
				return err
			}
			if err := ctx.Fiber().Dispose(); err != nil {
				return err
			}
			afterDisposeErr = ctx.Effect(func() (func() error, error) {
				return nil, nil
			})
			return nil
		},
	})
	if !cleaned {
		t.Fatal("effects registered before self-dispose must be cleaned up")
	}
	if !errors.Is(afterDisposeErr, cordis.ErrInactive) {
		t.Fatalf("registration after self-dispose = %v, want ErrInactive", afterDisposeErr)
	}
	if f.State() != cordis.Disposed {
		t.Fatalf("state = %v, want disposed (never active)", f.State())
	}
}

// --- F7: all registrations fail after dispose ---

func TestF7InactiveAfterDispose(t *testing.T) {
	ctx := cordis.New()
	var pluginCtx *cordis.Context
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f7",
		Apply: func(ctx *cordis.Context, _ any) error {
			pluginCtx = ctx
			return nil
		},
	})
	if err := f.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if _, err := pluginCtx.Plugin(&cordis.Plugin{Name: "late"}, nil); !errors.Is(err, cordis.ErrInactive) {
		t.Fatalf("Plugin after dispose = %v, want ErrInactive", err)
	}
	if err := pluginCtx.Effect(func() (func() error, error) { return nil, nil }); !errors.Is(err, cordis.ErrInactive) {
		t.Fatalf("Effect after dispose = %v, want ErrInactive", err)
	}
	if _, err := cordis.On(pluginCtx, cordis.NewEmitEvent[int]("f7/late"), func(int) {}); !errors.Is(err, cordis.ErrInactive) {
		t.Fatalf("On after dispose = %v, want ErrInactive", err)
	}
	if err := pluginCtx.Go(func(context.Context) error { return nil }); !errors.Is(err, cordis.ErrInactive) {
		t.Fatalf("Go after dispose = %v, want ErrInactive", err)
	}
}

// --- F8: nested plugins ---

func TestF8NestedPlugins(t *testing.T) {
	leaf := &cordis.Plugin{Name: "leaf", Apply: func(ctx *cordis.Context, _ any) error { return nil }}
	var midFiber, leafFiber *cordis.Fiber
	mid := &cordis.Plugin{
		Name: "mid",
		Apply: func(ctx *cordis.Context, _ any) error {
			var err error
			leafFiber, err = ctx.Plugin(leaf, nil)
			return err
		},
	}
	top := &cordis.Plugin{
		Name: "top",
		Apply: func(ctx *cordis.Context, _ any) error {
			var err error
			midFiber, err = ctx.Plugin(mid, nil)
			return err
		},
	}

	// Parent disposal tears the whole subtree down.
	ctx := cordis.New()
	f := mount(t, ctx, top)
	if err := f.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	for name, fb := range map[string]*cordis.Fiber{"top": f, "mid": midFiber, "leaf": leafFiber} {
		if fb.State() != cordis.Disposed {
			t.Fatalf("%s state = %v, want disposed", name, fb.State())
		}
	}

	// Disposing a child leaves the parent alive.
	ctx2 := cordis.New()
	topFiber := mount(t, ctx2, top)
	if err := midFiber.Dispose(); err != nil {
		t.Fatalf("dispose mid: %v", err)
	}
	if midFiber.State() != cordis.Disposed || leafFiber.State() != cordis.Disposed {
		t.Fatalf("mid subtree must be disposed: mid=%v leaf=%v", midFiber.State(), leafFiber.State())
	}
	if topFiber.State() != cordis.Active {
		t.Fatalf("top state = %v, want active", topFiber.State())
	}
}

// --- F9: ctx.Go failure rolls back the effect ---

func TestF9GoFailureRollback(t *testing.T) {
	withLogs(t, func(logs *logBuf) {
		ctx := cordis.New()
		var gDone <-chan struct{}
		ready := make(chan struct{})
		released := make(chan struct{})
		f := mount(t, ctx, &cordis.Plugin{
			Name: "f9",
			Apply: func(ctx *cordis.Context, _ any) error {
				return ctx.Go(func(gctx context.Context) error {
					gDone = gctx.Done()
					close(ready) // synchronize the gDone write with the test
					<-released
					return errors.New("boom")
				})
			},
		})
		<-ready
		close(released)
		// The rollback cancels the goroutine's context: gDone must close.
		select {
		case <-gDone:
		case <-time.After(5 * time.Second):
			t.Fatal("rollback did not cancel the goroutine context")
		}
		if f.State() != cordis.Active {
			t.Fatalf("state = %v, want active (task failure must not fail the fiber)", f.State())
		}
		if !strings.Contains(logs.String(), "tracked goroutine failed") {
			t.Fatalf("failure not logged, got: %q", logs.String())
		}
		if err := f.Dispose(); err != nil {
			t.Fatalf("dispose: %v", err)
		}
	})
}

// --- F9b: ctx.Go panic captures a runtime stack via callFn ---
//
// Regression test for the 2026-09-22 terminal_open panic: the callFn
// used to swallow the panic via `fmt.Errorf("%v", r)`, dropping the
// runtime stack so the only breadcrumb operators had was a one-line
// `runtime error: invalid memory address or nil pointer dereference`
// attributed to a fiber name. The fix logs `tracked goroutine panic
// stack` (separate msg, same level) with `panic` + `stack` attrs;
// this test pins both messages and the stack attribute so any future
// refactor that re-drops the stack fails loud.
func TestF9bGoPanicCapturesStack(t *testing.T) {
	withLogs(t, func(logs *logBuf) {
		ctx := cordis.New()
		f := mount(t, ctx, &cordis.Plugin{
			Name: "f9b",
			Apply: func(ctx *cordis.Context, _ any) error {
				// Simulate the suspected nil deref: a typed nil interface
				// satisfies the fn type but its concrete method receiver
				// is nil, so the first method call panics. The stack will
				// point inside this closure.
				return ctx.Go(func(gctx context.Context) error {
					var p *struct{ X int }
					_ = p.X // nil deref
					return nil
				})
			},
		})

		// Wait for the panic to be caught + logged.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(logs.String(), "tracked goroutine panic stack") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		if !strings.Contains(logs.String(), "tracked goroutine panic stack") {
			t.Fatalf("panic-stack log not emitted, got: %q", logs.String())
		}
		if !strings.Contains(logs.String(), "tracked goroutine failed") {
			t.Fatalf("legacy panic-failure log not emitted, got: %q", logs.String())
		}
		// The stack must reference goroutine.go (the recover site) AND
		// fiber_test.go (this test's panic site) — proving the trace
		// spans the full recover→panic boundary.
		if !strings.Contains(logs.String(), "goroutine.go") {
			t.Fatalf("stack missing recover site (goroutine.go), got: %q", logs.String())
		}
		if !strings.Contains(logs.String(), "fiber_test.go") {
			t.Fatalf("stack missing panic site (fiber_test.go), got: %q", logs.String())
		}
		if f.State() != cordis.Active {
			t.Fatalf("state = %v, want active (panic must not fail the fiber)", f.State())
		}
	})
}

// --- F10: ctx.Go cancellation propagates before Dispose returns ---

func TestF10GoCancelOnDispose(t *testing.T) {
	ctx := cordis.New()
	var exited atomic.Bool
	f := mount(t, ctx, &cordis.Plugin{
		Name: "f10",
		Apply: func(ctx *cordis.Context, _ any) error {
			return ctx.Go(func(gctx context.Context) error {
				<-gctx.Done()
				exited.Store(true)
				return nil
			})
		},
	})
	if err := f.Dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if !exited.Load() {
		t.Fatal("goroutine must have exited before Dispose returned")
	}
	if f.State() != cordis.Disposed {
		t.Fatalf("state = %v, want disposed", f.State())
	}
}

// --- hardening patch #6 extras ---

// internal/plugin is published before dependency resolution and Apply, with
// the child already owned by the parent's disposer list. The JS fiber emits
// it from the constructor, while the state is still PENDING.
func TestInternalPluginPublication(t *testing.T) {
	ctx := cordis.New()
	var seen *cordis.Fiber
	var seenState cordis.State
	if _, err := ctx.OnRaw("internal/plugin", func(args ...any) {
		seen = args[0].(*cordis.Fiber)
		seenState = seen.State()
	}); err != nil {
		t.Fatal(err)
	}
	f := mount(t, ctx, &cordis.Plugin{Name: "target", Apply: func(ctx *cordis.Context, _ any) error { return nil }})
	if seen != f {
		t.Fatal("internal/plugin must receive the new fiber")
	}
	if seenState != cordis.Pending {
		t.Fatalf("fiber state at publication = %v, want pending", seenState)
	}
}

// A panicking internal/plugin listener must not abort the mount
// (teardown-notification failures are contained per observer).
func TestInternalListenerPanicContained(t *testing.T) {
	withLogs(t, func(logs *logBuf) {
		ctx := cordis.New()
		if _, err := ctx.OnRaw("internal/plugin", func(...any) { panic("boom") }); err != nil {
			t.Fatal(err)
		}
		f := mount(t, ctx, &cordis.Plugin{Name: "target", Apply: func(ctx *cordis.Context, _ any) error { return nil }})
		if err := f.Wait(); err != nil {
			t.Fatalf("mount must survive the listener panic, got: %v", err)
		}
		if f.State() != cordis.Active {
			t.Fatalf("state = %v, want active", f.State())
		}
		if !strings.Contains(logs.String(), "event listener panicked") {
			t.Fatalf("panic not logged, got: %q", logs.String())
		}
	})
}

// Errors from async disposers are joined into the Dispose result.
func TestAsyncDisposerErrorJoined(t *testing.T) {
	ctx := cordis.New()
	f := mount(t, ctx, &cordis.Plugin{
		Name: "async-err",
		Apply: func(ctx *cordis.Context, _ any) error {
			return ctx.EffectAsync(func() (func() error, error) {
				return func() error { return errors.New("async boom") }, nil
			})
		},
	})
	err := f.Dispose()
	if err == nil || !strings.Contains(err.Error(), "async boom") {
		t.Fatalf("Dispose error = %v, want async boom", err)
	}
}
