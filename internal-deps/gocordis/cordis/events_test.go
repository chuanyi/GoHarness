package cordis_test

// Acceptance tests for the M2 typed event system, corresponding to cases
// E1-E13 in docs/00-core-design.md. All tests must pass under -race.

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"
)

// E1: emit runs listeners synchronously in registration order, without
// collecting values.
func TestE1EmitOrder(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewEmitEvent[int]("e1/ping")
	var order []string
	if _, err := cordis.On(ctx, e, func(int) { order = append(order, "a") }); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.On(ctx, e, func(int) { order = append(order, "b") }); err != nil {
		t.Fatal(err)
	}
	cordis.Emit(ctx, e, 1) // no listeners for the payload to return to — value ignored
	if got := strings.Join(order, ","); got != "a,b" {
		t.Fatalf("order = %q, want a,b", got)
	}
	// Dispatching an event nobody listens to is a no-op.
	cordis.Emit(ctx, cordis.NewEmitEvent[int]("e1/nobody"), 1)
}

// E2: a panicking emit listener propagates and interrupts later listeners.
func TestE2EmitPanicPropagates(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewEmitEvent[int]("e2/boom")
	after := 0
	if _, err := cordis.On(ctx, e, func(int) { panic("boom") }); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.On(ctx, e, func(int) { after++ }); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("panic must propagate out of Emit")
			}
		}()
		cordis.Emit(ctx, e, 1)
	}()
	if after != 0 {
		t.Fatalf("listener after the panic ran %d times, want 0", after)
	}
}

// E3: parallel listeners run concurrently, all are joined, and errors
// aggregate.
func TestE3ParallelConcurrentAndAggregate(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewParallelEvent[int]("e3/fanout")
	var started atomic.Int32
	release := make(chan struct{})
	for range 3 {
		if _, err := cordis.OnParallel(ctx, e, func(int) error {
			started.Add(1)
			<-release
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	errs := make(chan error, 1)
	go func() { errs <- cordis.Parallel(ctx, e, 1) }()
	// Sequential dispatch would block on the first listener's release wait.
	deadline := time.After(5 * time.Second)
	for started.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("only %d/3 parallel listeners started", started.Load())
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	if err := <-errs; err != nil {
		t.Fatalf("Parallel: %v", err)
	}

	// Failure aggregation: two errors surface via errors.Join.
	e2 := cordis.NewParallelEvent[int]("e3/errs")
	for _, msg := range []string{"boom1", "boom2"} {
		msg := msg
		if _, err := cordis.OnParallel(ctx, e2, func(int) error {
			if msg == "boom1" {
				panic(msg) // panics convert to errors too
			}
			return errors.New(msg)
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := cordis.Parallel(ctx, e2, 1)
	if err == nil || !strings.Contains(err.Error(), "boom1") || !strings.Contains(err.Error(), "boom2") {
		t.Fatalf("aggregated error = %v, want boom1 and boom2", err)
	}
}

// E4: serial short-circuits on the first non-trivial result.
func TestE4SerialFirstResultWins(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewSerialEvent[int, string]("e4/chain")
	calls := 0
	register := func(cb func(int) (string, error)) {
		if _, err := cordis.OnSerial(ctx, e, cb); err != nil {
			t.Fatal(err)
		}
	}
	register(func(int) (string, error) { calls++; return "", nil })       // zero value: continue
	register(func(int) (string, error) { calls++; return "winner", nil }) // short-circuit
	register(func(int) (string, error) { calls++; return "later", nil })  // never runs
	r, err := cordis.Serial(ctx, e, 1)
	if err != nil || r != "winner" {
		t.Fatalf("Serial = %q/%v, want winner/nil", r, err)
	}
	if calls != 2 {
		t.Fatalf("listener calls = %d, want 2", calls)
	}
}

// E5: a serial error short-circuits and takes precedence over the result.
func TestE5SerialErrorWins(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewSerialEvent[int, string]("e5/chain")
	calls := 0
	if _, err := cordis.OnSerial(ctx, e, func(int) (string, error) {
		calls++
		return "partial", errors.New("stop")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnSerial(ctx, e, func(int) (string, error) { calls++; return "later", nil }); err != nil {
		t.Fatal(err)
	}
	r, err := cordis.Serial(ctx, e, 1)
	if err == nil || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("Serial error = %v, want stop", err)
	}
	if r != "partial" {
		t.Fatalf("Serial result = %q, want partial (returned alongside the error)", r)
	}
	if calls != 1 {
		t.Fatalf("listener calls = %d, want 1", calls)
	}
}

// E6: bail is Serial's synchronous sibling (identical implementation in Go,
// see the package doc).
func TestE6BailMatchesSerial(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewBailEvent[int, int]("e6/chain")
	calls := 0
	if _, err := cordis.OnBail(ctx, e, func(int) (int, error) { calls++; return 0, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnBail(ctx, e, func(int) (int, error) { calls++; return 42, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnBail(ctx, e, func(int) (int, error) { calls++; return 0, nil }); err != nil {
		t.Fatal(err)
	}
	r, err := cordis.Bail(ctx, e, 1)
	if err != nil || r != 42 {
		t.Fatalf("Bail = %d/%v, want 42/nil", r, err)
	}
	if calls != 2 {
		t.Fatalf("listener calls = %d, want 2", calls)
	}
}

// E7: waterfall listeners wrap the downstream result from inside out.
func TestE7WaterfallWrapping(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewWaterfallEvent[int, int]("e7/transform")
	if _, err := cordis.OnWaterfall(ctx, e, func(_ int, next func() (int, error)) (int, error) {
		r, err := next()
		return r * 10, err // outermost: multiplies last
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWaterfall(ctx, e, func(_ int, next func() (int, error)) (int, error) {
		r, err := next()
		return r + 1, err // innermost: adds first
	}); err != nil {
		t.Fatal(err)
	}
	r, err := cordis.Waterfall(ctx, e, 0, func() (int, error) { return 5, nil })
	if err != nil || r != 60 {
		t.Fatalf("Waterfall = %d/%v, want (5+1)*10 = 60", r, err)
	}
}

// E8: a waterfall listener that does not call next vetoes downstream.
func TestE8WaterfallVeto(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewWaterfallEvent[int, int]("e8/veto")
	downstream, fallbackRan := 0, 0
	if _, err := cordis.OnWaterfall(ctx, e, func(int, func() (int, error)) (int, error) {
		return 99, nil // veto: next is never called
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWaterfall(ctx, e, func(_ int, next func() (int, error)) (int, error) {
		downstream++
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	r, err := cordis.Waterfall(ctx, e, 0, func() (int, error) { fallbackRan++; return 1, nil })
	if err != nil || r != 99 {
		t.Fatalf("Waterfall = %d/%v, want 99/nil", r, err)
	}
	if downstream != 0 || fallbackRan != 0 {
		t.Fatalf("vetoed listeners ran: downstream=%d fallback=%d, want 0/0", downstream, fallbackRan)
	}
}

// E9: listeners are removed automatically when their fiber unloads.
func TestE9ListenerAutoUnregister(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewEmitEvent[int]("e9/hook")
	hits := 0
	f := mount(t, ctx, &cordis.Plugin{
		Name: "e9",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := cordis.On(ctx, e, func(int) { hits++ })
			return err
		},
	})
	cordis.Emit(ctx, e, 1)
	if hits != 1 {
		t.Fatalf("hits while mounted = %d, want 1", hits)
	}
	if err := f.Dispose(); err != nil {
		t.Fatal(err)
	}
	cordis.Emit(ctx, e, 1)
	if hits != 1 {
		t.Fatalf("hits after unload = %d, want 1 (listener must be gone)", hits)
	}
}

// E10: once listeners remove themselves after the first invocation.
func TestE10Once(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewEmitEvent[int]("e10/once")
	hits := 0
	if _, err := cordis.Once(ctx, e, func(int) { hits++ }); err != nil {
		t.Fatal(err)
	}
	cordis.Emit(ctx, e, 1)
	cordis.Emit(ctx, e, 1)
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
}

// E11: prepend reorders listeners; global listeners bypass scope filters.
func TestE11PrependAndGlobal(t *testing.T) {
	ctx := cordis.New()
	e := cordis.NewEmitEvent[int]("e11/opts")
	var order []string
	if _, err := cordis.On(ctx, e, func(int) { order = append(order, "a") }); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWithOptions(ctx, e, cordis.ListenerOptions{Prepend: true}, func(int) {
		order = append(order, "b")
	}); err != nil {
		t.Fatal(err)
	}
	cordis.Emit(ctx, e, 1)
	if got := strings.Join(order, ","); got != "b,a" {
		t.Fatalf("order = %q, want b,a (prepend)", got)
	}

	rejectAll := func(*cordis.Context) bool { return false }
	globalHits := 0
	if _, err := cordis.OnWithOptions(ctx, e, cordis.ListenerOptions{Global: true}, func(int) {
		globalHits++
	}); err != nil {
		t.Fatal(err)
	}
	cordis.EmitScoped(ctx, e, rejectAll, 1)
	if globalHits != 1 {
		t.Fatalf("global listener hits = %d, want 1 (filter bypass)", globalHits)
	}
	if got := strings.Join(order, ","); got != "b,a" {
		t.Fatalf("non-global listeners must stay filtered: order = %q", got)
	}
}

// E12: the payload type is checked at compile time (the listener signature
// itself is the proof); the value flows through intact.
func TestE12TypedPayload(t *testing.T) {
	ctx := cordis.New()
	type payload struct{ X int }
	e := cordis.NewEmitEvent[payload]("e12/typed")
	var got payload
	if _, err := cordis.On(ctx, e, func(p payload) { got = p }); err != nil {
		t.Fatal(err)
	}
	cordis.Emit(ctx, e, payload{X: 42})
	if got.X != 42 {
		t.Fatalf("payload.X = %d, want 42", got.X)
	}
}

// E13: re-registering an event name with a different mode or payload type
// panics; the same identity is fine.
func TestE13EventNameConflict(t *testing.T) {
	cordis.NewEmitEvent[int]("e13/clash")
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("conflicting registration must panic")
			}
		}()
		cordis.NewEmitEvent[string]("e13/clash")
	}()
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("conflicting mode registration must panic")
			}
		}()
		cordis.NewParallelEvent[int]("e13/clash")
	}()
	// Same identity twice is legal (two packages may declare one event).
	cordis.NewEmitEvent[int]("e13/clash")
}
