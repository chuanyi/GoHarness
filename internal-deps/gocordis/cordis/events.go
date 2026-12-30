package cordis

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Typed events replace the upstream TS declaration merging: an event value
// carries its payload type and its dispatch mode, so listener signatures and
// dispatch calls are checked at compile time. The mode is part of the event's
// identity — a name registered with a different mode or payload type panics
// at New*Event (E13), which is stricter than the upstream docgen cross-check.
//
// Go methods cannot introduce type parameters, so registration and dispatch
// are package-level functions taking the context first (the context package
// convention): cordis.On(ctx, event, listener), cordis.Emit(ctx, event, p).
//
// Five modes (upstream semantics, see docs/00-core-design.md contract #6):
//
//   - Emit: synchronous broadcast in registration order, no return value;
//     listener panics propagate (except internal/ events, contained per
//     listener).
//   - Parallel: all listeners run concurrently (goroutines) and are joined;
//     listener errors aggregate via errors.Join.
//   - Serial / Bail: listeners run in order; the first listener returning a
//     non-zero result or a non-nil error short-circuits the rest. The two
//     modes are implemented identically in Go — the JS await/sync split
//     does not exist under the scheduler lock; async work belongs in ctx.Go.
//   - Waterfall: surrounding middleware, listeners receive (payload, next);
//     calling next() descends to the next listener or the fallback, not
//     calling it short-circuits (veto).
//
// Legacy string-keyed access (framework internals like internal/plugin) is
// available via OnRaw/EmitRaw.

// --- event values ---

type mode int

const (
	modeEmit mode = iota
	modeParallel
	modeSerial
	modeBail
	modeWaterfall
)

func (m mode) String() string {
	switch m {
	case modeEmit:
		return "emit"
	case modeParallel:
		return "parallel"
	case modeSerial:
		return "serial"
	case modeBail:
		return "bail"
	case modeWaterfall:
		return "waterfall"
	}
	return "unknown"
}

// EmitEvent is a fire-and-forget event. See NewEmitEvent.
type EmitEvent[T any] struct{ name string }

// NewEmitEvent declares an emit-mode event with payload type T.
func NewEmitEvent[T any](name string) EmitEvent[T] {
	registerEvent(name, modeEmit, reflect.TypeOf((*T)(nil)).Elem())
	return EmitEvent[T]{name: name}
}

// Name returns the event's name.
func (e EmitEvent[T]) Name() string { return e.name }

// ParallelEvent is a fan-out event whose listeners return an error. See
// NewParallelEvent.
type ParallelEvent[T any] struct{ name string }

// NewParallelEvent declares a parallel-mode event with payload type T.
func NewParallelEvent[T any](name string) ParallelEvent[T] {
	registerEvent(name, modeParallel, reflect.TypeOf((*T)(nil)).Elem())
	return ParallelEvent[T]{name: name}
}

// Name returns the event's name.
func (e ParallelEvent[T]) Name() string { return e.name }

// SerialEvent is a sequential event whose listeners return (result, error);
// the first non-trivial answer wins. See NewSerialEvent.
type SerialEvent[T, R any] struct{ name string }

// NewSerialEvent declares a serial-mode event with payload type T and result
// type R.
func NewSerialEvent[T, R any](name string) SerialEvent[T, R] {
	registerEvent(name, modeSerial, reflect.TypeOf((*T)(nil)).Elem())
	return SerialEvent[T, R]{name: name}
}

// Name returns the event's name.
func (e SerialEvent[T, R]) Name() string { return e.name }

// BailEvent is the synchronous sibling of SerialEvent (identical in Go, see
// the package doc). See NewBailEvent.
type BailEvent[T, R any] struct{ name string }

// NewBailEvent declares a bail-mode event with payload type T and result
// type R.
func NewBailEvent[T, R any](name string) BailEvent[T, R] {
	registerEvent(name, modeBail, reflect.TypeOf((*T)(nil)).Elem())
	return BailEvent[T, R]{name: name}
}

// Name returns the event's name.
func (e BailEvent[T, R]) Name() string { return e.name }

// WaterfallEvent is a middleware-style event whose listeners receive a next
// continuation. See NewWaterfallEvent.
type WaterfallEvent[T, R any] struct{ name string }

// NewWaterfallEvent declares a waterfall-mode event with payload type T and
// result type R. Use pointer payloads (*Request) for cooperative listeners
// that mutate a shared object (the upstream idiom).
func NewWaterfallEvent[T, R any](name string) WaterfallEvent[T, R] {
	registerEvent(name, modeWaterfall, reflect.TypeOf((*T)(nil)).Elem())
	return WaterfallEvent[T, R]{name: name}
}

// Name returns the event's name.
func (e WaterfallEvent[T, R]) Name() string { return e.name }

// --- global name registry (conflict detection) ---

type eventKey struct {
	mode    mode
	payload reflect.Type
}

var eventRegistry = struct {
	mu     sync.Mutex
	events map[string]eventKey
}{events: map[string]eventKey{}}

// registerEvent records an event's (name, mode, payload type) identity.
// Registering the same identity twice is fine (two packages may declare the
// same event independently); a differing identity for an existing name is a
// programming error and panics.
func registerEvent(name string, m mode, payload reflect.Type) {
	eventRegistry.mu.Lock()
	defer eventRegistry.mu.Unlock()
	if prev, ok := eventRegistry.events[name]; ok && (prev.mode != m || prev.payload != payload) {
		panic(fmt.Sprintf(
			"cordis: event %q already registered as %s with payload %s, cannot re-register as %s with payload %s",
			name, prev.mode, prev.payload, m, payload))
	}
	eventRegistry.events[name] = eventKey{mode: m, payload: payload}
}

// EnumerateEvents returns the names of all events registered via NewEmitEvent /
// NewParallelEvent / NewSerialEvent / NewBailEvent / NewWaterfallEvent at
// init time. The result is sorted for deterministic diff output. Consumed by
// the contract_dump build-tag test (host/typert/gateway) to produce
// go-harness-contract.json for scripts/wire-diff.mjs. Safe for concurrent use.
func EnumerateEvents() []string {
	eventRegistry.mu.Lock()
	defer eventRegistry.mu.Unlock()
	out := make([]string, 0, len(eventRegistry.events))
	for name := range eventRegistry.events {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// --- listener storage ---

// typedEvent is the per-tree listener list of one event.
type typedEvent struct {
	name  string
	mode  mode
	hooks []*typedHook
}

// typedHook is one listener; cb holds the mode-specific typed function,
// boxed through a func(any) wrapper at registration.
type typedHook struct {
	ctx    *Context
	cb     any
	global bool
}

// ListenerOptions tunes a listener registration (upstream on() options).
type ListenerOptions struct {
	// Prepend runs the listener before previously registered ones.
	Prepend bool
	// Global listeners bypass scope filters (EmitScoped).
	Global bool
}

// addTyped registers a typed listener; the scheduler lock must be held.
func (ctx *Context) addTyped(name string, m mode, opts ListenerOptions, cb any) (func(), error) {
	t := ctx.tree
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	te := t.typed[name]
	if te == nil {
		te = &typedEvent{name: name, mode: m}
		t.typed[name] = te
	}
	if te.mode != m {
		return nil, fmt.Errorf("cordis: event %q is a %s event, cannot register a %s listener", name, te.mode, m)
	}
	h := &typedHook{ctx: ctx, cb: cb, global: opts.Global}
	t.hookMu.Lock()
	if opts.Prepend {
		te.hooks = append([]*typedHook{h}, te.hooks...)
	} else {
		te.hooks = append(te.hooks, h)
	}
	t.hookMu.Unlock()
	return ctx.listenerDisposer(func() { unregisterTyped(te, h) }), nil
}

// Registration, dispatch and fiber unload take sched before hookMu. Manual
// removal takes only hookMu: Parallel holds sched while joining callbacks
// that may remove themselves. Never call user code or acquire sched under
// hookMu. The entry CAS selects the remover, not the owner of the list.
func (ctx *Context) listenerDisposer(remove func()) func() {
	t := ctx.tree
	entry := &disposerEntry{fn: func() error {
		t.hookMu.Lock()
		defer t.hookMu.Unlock()
		remove()
		return nil
	}}
	ctx.fiber.disposers = append(ctx.fiber.disposers, entry)
	return func() {
		t.hookMu.Lock()
		defer t.hookMu.Unlock()
		if entry.removed.CompareAndSwap(false, true) {
			remove()
		}
	}
}

func unregisterTyped(te *typedEvent, h *typedHook) {
	for i, x := range te.hooks {
		if x == h {
			te.hooks = slices.Delete(te.hooks, i, i+1)
			return
		}
	}
}

// --- registration ---

// On registers a listener on an emit-mode event, tied to the current fiber
// (removed automatically on unload). The returned disposer removes it early.
func On[T any](ctx *Context, e EmitEvent[T], cb func(payload T)) (func(), error) {
	return ctx.lockAdd(e.name, modeEmit, ListenerOptions{}, func(p any) { cb(p.(T)) })
}

// OnWithOptions is On with ordering/visibility options (upstream on()
// {prepend, global}).
func OnWithOptions[T any](ctx *Context, e EmitEvent[T], opts ListenerOptions, cb func(payload T)) (func(), error) {
	return ctx.lockAdd(e.name, modeEmit, opts, func(p any) { cb(p.(T)) })
}

// Once registers a listener that removes itself after its first invocation.
func Once[T any](ctx *Context, e EmitEvent[T], cb func(payload T)) (func(), error) {
	// Publish the disposer before another goroutine can dispatch.
	ctx.tree.sched.Lock()
	defer ctx.tree.sched.Unlock()
	var dispose func()
	var err error
	dispose, err = On(ctx, e, func(p T) {
		dispose()
		cb(p)
	})
	return dispose, err
}

// OnParallel registers a listener on a parallel-mode event.
func OnParallel[T any](ctx *Context, e ParallelEvent[T], cb func(payload T) error) (func(), error) {
	return ctx.lockAdd(e.name, modeParallel, ListenerOptions{}, func(p any) error { return cb(p.(T)) })
}

// OnSerial registers a listener on a serial-mode event.
func OnSerial[T, R any](ctx *Context, e SerialEvent[T, R], cb func(payload T) (R, error)) (func(), error) {
	return ctx.lockAdd(e.name, modeSerial, ListenerOptions{}, func(p any) (R, error) { return cb(p.(T)) })
}

// OnBail registers a listener on a bail-mode event.
func OnBail[T, R any](ctx *Context, e BailEvent[T, R], cb func(payload T) (R, error)) (func(), error) {
	return ctx.lockAdd(e.name, modeBail, ListenerOptions{}, func(p any) (R, error) { return cb(p.(T)) })
}

// OnWaterfall registers a listener on a waterfall-mode event. Only observers
// must call next(); returning without calling it is an intentional veto.
func OnWaterfall[T, R any](ctx *Context, e WaterfallEvent[T, R], cb func(payload T, next func() (R, error)) (R, error)) (func(), error) {
	return ctx.lockAdd(e.name, modeWaterfall, ListenerOptions{}, func(p any, next func() (R, error)) (R, error) {
		return cb(p.(T), next)
	})
}

// lockAdd wraps addTyped with the scheduler lock.
func (ctx *Context) lockAdd(name string, m mode, opts ListenerOptions, cb any) (func(), error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	return ctx.addTyped(name, m, opts, cb)
}

// --- dispatch ---

// Emit dispatches an emit-mode event synchronously in registration order.
// Listener panics propagate, interrupting later listeners (upstream emit
// contract); internal/ events are contained per listener instead.
func Emit[T any](ctx *Context, e EmitEvent[T], payload T) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	te := t.typed[e.name]
	if te == nil {
		return
	}
	contained := strings.HasPrefix(e.name, "internal/")
	for _, h := range t.snapshotHooks(te) {
		if contained {
			runContained(e.name, h, payload)
		} else {
			h.cb.(func(any))(payload)
		}
	}
}

// EmitScoped dispatches an emit-mode event to the listeners whose
// registering context passes the filter (the upstream emit with a thisArg
// carrying Context.filter), unless the listener is Global. Use
// Context.ScopeFilter to confine an event to an isolated subtree.
func EmitScoped[T any](ctx *Context, e EmitEvent[T], filter func(*Context) bool, payload T) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	te := t.typed[e.name]
	if te == nil {
		return
	}
	for _, h := range t.snapshotHooks(te) {
		if !h.global && filter != nil && !filter(h.ctx) {
			continue
		}
		h.cb.(func(any))(payload)
	}
}

// Parallel dispatches a parallel-mode event: every listener runs in its own
// goroutine, all are joined, and their errors aggregate via errors.Join.
// Parallel listeners must not call context APIs (the scheduler is held while
// they run).
func Parallel[T any](ctx *Context, e ParallelEvent[T], payload T) error {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	te := t.typed[e.name]
	if te == nil {
		return nil
	}
	hooks := t.snapshotHooks(te)
	results := make([]error, len(hooks))
	var wg sync.WaitGroup
	for i, h := range hooks {
		wg.Go(func() {
			results[i] = callErr(func() error { return h.cb.(func(any) error)(payload) })
		})
	}
	wg.Wait()
	// errors.Join drops nil entries, so the raw results slice is enough.
	return errors.Join(results...)
}

// Serial dispatches a serial-mode event: listeners run in registration
// order; the first one returning a non-zero result or a non-nil error wins
// and short-circuits the rest. An error takes precedence over a result.
func Serial[T, R any](ctx *Context, e SerialEvent[T, R], payload T) (R, error) {
	return serialDispatch[T, R](ctx, e.name, payload)
}

// Bail dispatches a bail-mode event; identical to Serial in Go (see the
// package doc).
func Bail[T, R any](ctx *Context, e BailEvent[T, R], payload T) (R, error) {
	return serialDispatch[T, R](ctx, e.name, payload)
}

func serialDispatch[T, R any](ctx *Context, name string, payload T) (R, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	var zero R
	te := t.typed[name]
	if te == nil {
		return zero, nil
	}
	for _, h := range t.snapshotHooks(te) {
		r, err := callRR(func() (R, error) { return h.cb.(func(any) (R, error))(payload) })
		if err != nil {
			return r, err
		}
		// A nil R (e.g. listeners registered with `R = any` returning
		// `nil`) is the "no answer" sentinel that lets the chain
		// continue. reflect.ValueOf on a nil interface returns the zero
		// Value, and zeroValue.IsZero() panics; check IsValid first so
		// we treat the zero-Value case the same as a true zero result.
		if rv := reflect.ValueOf(r); rv.IsValid() && !rv.IsZero() {
			return r, nil
		}
	}
	return zero, nil
}

// Waterfall dispatches a waterfall-mode event: a chain of surrounding
// middleware ending in the fallback. Each listener may transform the
// downstream result or veto by not calling next.
func Waterfall[T, R any](ctx *Context, e WaterfallEvent[T, R], payload T, fallback func() (R, error)) (R, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	var zero R
	if fallback == nil {
		fallback = func() (R, error) { return zero, nil }
	}
	hooks := t.snapshotHooks(t.typed[e.name])
	i := 0
	var next func() (R, error)
	next = func() (R, error) {
		if i >= len(hooks) {
			return fallback()
		}
		h := hooks[i]
		i++
		return callRR(func() (R, error) { return h.cb.(func(any, func() (R, error)) (R, error))(payload, next) })
	}
	return next()
}

// snapshotHooks returns a copy of the listener list (nil-safe) so dispatch
// is stable against registrations from inside listeners.
func (t *tree) snapshotHooks(te *typedEvent) []*typedHook {
	if te == nil {
		return nil
	}
	t.hookMu.Lock()
	defer t.hookMu.Unlock()
	return slices.Clone(te.hooks)
}

func runContained[T any](name string, h *typedHook, payload T) {
	defer func() {
		if r := recover(); r != nil {
			h.ctx.tree.log(slog.LevelError, "event listener panicked", "", "event", name, "panic", r)
		}
	}()
	h.cb.(func(any))(payload)
}

// callErr converts a listener panic into an error (parallel listeners).
func callErr(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("listener panicked: %v", r)
		}
	}()
	return fn()
}

// callRR converts a listener panic into an error (serial/waterfall
// listeners).
func callRR[R any](fn func() (R, error)) (r R, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("listener panicked: %v", v)
		}
	}()
	return fn()
}

// --- legacy untyped access (framework internals) ---

// rawHook is a listener on an untyped event name.
type rawHook struct {
	ctx *Context
	cb  func(args ...any)
}

// OnRaw registers a listener on an untyped event name, tied to the current
// fiber. Framework internals (internal/plugin, internal/service, ...) use
// this; plugins should prefer typed events.
func (ctx *Context) OnRaw(name string, cb func(args ...any)) (func(), error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	h := &rawHook{ctx: ctx, cb: cb}
	t.hookMu.Lock()
	t.hooks[name] = append(t.hooks[name], h)
	t.hookMu.Unlock()
	return ctx.listenerDisposer(func() { unregisterRaw(t, name, h) }), nil
}

func unregisterRaw(t *tree, name string, h *rawHook) {
	hooks := t.hooks[name]
	for i, x := range hooks {
		if x == h {
			t.hooks[name] = slices.Delete(hooks, i, i+1)
			return
		}
	}
}

// EmitRaw dispatches an untyped event name to its raw listeners. Listeners
// of internal events (internal/ prefix) are contained per listener so one
// failing observer cannot starve its peers (upstream hardening patch #6);
// public names propagate listener panics.
func (ctx *Context) EmitRaw(name string, args ...any) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	t.hookMu.Lock()
	hooks := slices.Clone(t.hooks[name])
	t.hookMu.Unlock()
	for _, h := range hooks {
		if strings.HasPrefix(name, "internal/") {
			runRawContained(name, h, args)
		} else {
			h.cb(args...)
		}
	}
}

func runRawContained(name string, h *rawHook, args []any) {
	defer func() {
		if r := recover(); r != nil {
			h.ctx.tree.log(slog.LevelError, "event listener panicked", "", "event", name, "panic", r)
		}
	}()
	h.cb(args...)
}
