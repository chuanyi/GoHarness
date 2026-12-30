package cordis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// epochInactive marks a fiber whose declared dependencies are not (all)
// available. Fibers with no declared dependencies use the empty string as
// their epoch instead — always runnable.
const epochInactive = "__INACTIVE__"

// asyncTimeout bounds how long an unload waits for async disposers and for
// tracked goroutines to exit after cancellation. Exported so tests can
// shorten it.
var asyncTimeout = 30 * time.Second

// disposerEntry is one registration on a fiber's disposer list. Removed
// entries are skipped by unload; the flag is atomic so goroutine failure
// rollback can mark an entry without holding the scheduler lock.
//
// Async entries have two phases: cancel runs fast under the scheduler lock
// (e.g. cancelling the ctx.Go context); fn is the join, which unload runs
// without the lock so goroutines waking from the cancellation can still
// use context APIs while the fiber finishes tearing down.
type disposerEntry struct {
	fn      func() error
	async   bool
	cancel  func()
	removed atomic.Bool
}

// Fiber is the runtime instance of one mounted plugin. Every mount creates a
// child context plus a fiber driving its lifecycle.
type Fiber struct {
	uid    uint64
	plugin *Plugin
	config any

	// inject is the declared dependency list; store is the snapshot of
	// resolved impls; epoch is the dependency fingerprint (the concatenation
	// of dependency fiber uids, or epochInactive while unsatisfied). The
	// state machine reloads the plugin whenever the epoch changes — the
	// upstream reactive dependency graph.
	inject []string
	store  map[string]*impl
	epoch  string

	// disposed and transitioning are guarded by the tree scheduler lock.
	disposed      bool
	transitioning bool

	ctx         *Context
	tree        *tree
	parentEntry *disposerEntry // owned by the parent fiber's disposer list
	stdCtx      context.Context
	cancelStd   context.CancelFunc

	// smu guards state, err and settled for cross-goroutine readers; all
	// mutations happen under the tree scheduler lock.
	smu     sync.Mutex
	state   State
	err     error
	settled chan struct{}

	// disposers is guarded by the tree scheduler lock.
	disposers []*disposerEntry
}

// State returns the current lifecycle state.
func (f *Fiber) State() State {
	f.smu.Lock()
	defer f.smu.Unlock()
	return f.state
}

// Err returns the Apply error if the fiber is Failed.
func (f *Fiber) Err() error {
	f.smu.Lock()
	defer f.smu.Unlock()
	return f.err
}

// Config returns the config the plugin was mounted with.
func (f *Fiber) Config() any { return f.config }

// Name returns the plugin's display name.
func (f *Fiber) Name() string {
	if f.plugin != nil && f.plugin.Name != "" {
		return f.plugin.Name
	}
	return "<anonymous>"
}

// Wait blocks until the fiber leaves transitional states (Loading/Unloading)
// and returns the Apply error if the fiber ended up Failed. PENDING is a
// settled state: Wait returns without error while dependencies are missing.
func (f *Fiber) Wait() error {
	for {
		f.smu.Lock()
		state, settled, err := f.state, f.settled, f.err
		f.smu.Unlock()
		switch state {
		case Loading, Unloading:
			<-settled
		default:
			return err
		}
	}
}

// Dispose tears the fiber down: disposers run LIFO, child plugins are
// disposed recursively. Idempotent — repeated calls return the same result.
// Errors from disposers are logged and joined into the returned error.
func (f *Fiber) Dispose() error {
	f.tree.sched.Lock()
	defer f.tree.sched.Unlock()
	return f.disposeLocked()
}

// disposeLocked performs the teardown; the scheduler lock must be held.
func (f *Fiber) disposeLocked() error {
	// Detach from the parent's disposer list first so the parent's own
	// unload never runs this child twice.
	if f.parentEntry != nil {
		f.parentEntry.removed.Store(true)
		f.parentEntry = nil
	}
	if f.disposed {
		return nil
	}
	f.disposed = true
	f.leaveRegistry()
	f.setState(Unloading)
	errs := f.unload()
	f.setState(Disposed)
	// Republish internal/plugin so observers (the loader's self-disable
	// write-back) can tell a mount publication (state PENDING) from a
	// disposal (state DISPOSED). The JS fiber emits the same event from its
	// dispose callback.
	f.ctx.EmitRaw("internal/plugin", f)
	return errors.Join(errs...)
}

// leaveRegistry drops the fiber from the tree's fiber list and its plugin's
// runtime; the runtime disappears with its last fiber (upstream registry
// semantics). The scheduler lock must be held.
func (f *Fiber) leaveRegistry() {
	t := f.tree
	for i, x := range t.fibers {
		if x == f {
			t.fibers = append(t.fibers[:i], t.fibers[i+1:]...)
			break
		}
	}
	if f.plugin == nil {
		return
	}
	rt := t.runtimes[f.plugin]
	if rt == nil {
		return
	}
	for i, x := range rt.Fibers {
		if x == f {
			rt.Fibers = append(rt.Fibers[:i], rt.Fibers[i+1:]...)
			break
		}
	}
	if len(rt.Fibers) == 0 {
		delete(t.runtimes, f.plugin)
	}
}

// unload runs every remaining disposer: sync ones LIFO in the caller
// goroutine under the scheduler lock; async ones have their fast cancel
// phase run under the lock and their join phase run without it, so
// goroutines waking from the cancellation can still use context APIs while
// the fiber finishes tearing down. Entries are marked removed before
// running so an unload and an explicit disposer can never both fire one.
// The scheduler lock must be held on entry and is held on return.
func (f *Fiber) unload() []error {
	t := f.tree
	entries := f.disposers
	f.disposers = nil
	var errs []error
	var asyncs []*disposerEntry
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.fn == nil || !e.removed.CompareAndSwap(false, true) {
			continue
		}
		if e.async {
			if e.cancel != nil {
				e.cancel() // fast phase: under the lock
			}
			asyncs = append(asyncs, e)
			continue
		}
		if err := runDisposer(e.fn); err != nil {
			t.log(slog.LevelError, "disposer failed", f.Name(), "error", err)
			errs = append(errs, err)
		}
	}
	if len(asyncs) > 0 {
		// Join outside the scheduler lock (the JS event loop interleaves
		// during async teardown, and holding the lock while joining would
		// deadlock waking goroutines that call context APIs). Mid-join
		// epoch changes are deferred by the settle/transitioning flag, so
		// this gap is safe.
		t.sched.Unlock()
		results := make([]error, len(asyncs))
		var wg sync.WaitGroup
		for i, e := range asyncs {
			wg.Go(func() {
				results[i] = runDisposer(e.fn)
			})
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(asyncTimeout):
			t.log(slog.LevelError, "async disposer timed out", f.Name())
		}
		t.sched.Lock()
		for _, err := range results {
			if err != nil {
				t.log(slog.LevelError, "async disposer failed", f.Name(), "error", err)
				errs = append(errs, err)
			}
		}
	}
	return errs
}

// runDisposer converts a disposer panic into an error.
func runDisposer(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("disposer panicked: %v", r)
		}
	}()
	return fn()
}

func (f *Fiber) stateVal() State {
	f.smu.Lock()
	defer f.smu.Unlock()
	return f.state
}

// setState records a transition; the scheduler lock must be held. Leaving a
// transitional state closes the settled channel so Waiters can re-check.
func (f *Fiber) setState(s State) {
	f.smu.Lock()
	f.state = s
	if s != Loading && s != Unloading {
		close(f.settled)
		f.settled = make(chan struct{})
	}
	f.smu.Unlock()
}

// canRegister reports whether the fiber accepts new registrations. Rejected
// only while unloading or disposed (upstream contract: pending and loading
// remain legal).
func (f *Fiber) canRegister() bool {
	switch f.stateVal() {
	case Unloading, Disposed:
		return false
	}
	return true
}

// runApply validates the config and executes the plugin body, converting
// panics into errors.
func (f *Fiber) runApply() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("plugin %s panicked: %v", f.Name(), r)
		}
	}()
	if err := f.validate(f.config); err != nil {
		return err
	}
	f.setState(Loading)
	if f.plugin.Apply == nil {
		return nil
	}
	return f.plugin.Apply(f.ctx, f.config)
}

// initialRefresh resolves the declared dependencies once at mount time and
// starts the state machine. The scheduler lock must be held.
func (f *Fiber) initialRefresh() {
	if len(f.inject) == 0 {
		f.setEpoch("")
		return
	}
	for _, name := range f.inject {
		f.checkImpl(name)
	}
	f.refresh()
}

// refresh recomputes the epoch fingerprint from the resolved dependencies.
// The scheduler lock must be held.
func (f *Fiber) refresh() {
	if len(f.inject) == 0 {
		f.setEpoch("")
		return
	}
	epoch := ""
	for _, name := range f.inject {
		im, ok := f.store[name]
		if !ok {
			f.setEpoch(epochInactive)
			return
		}
		epoch += ":" + strconv.FormatUint(im.fiber.uid, 10)
	}
	f.setEpoch(epoch)
}

// setEpoch records a new dependency fingerprint and drives the state machine
// unless a transition is already running, in which case the transition
// re-checks the epoch when it finishes (the upstream inertia deferral). The
// scheduler lock must be held.
func (f *Fiber) setEpoch(epoch string) {
	if f.disposed || epoch == f.epoch {
		return
	}
	f.epoch = epoch
	if f.transitioning {
		return
	}
	f.settle()
}

// settle consumes the current epoch: it unloads whatever is loaded (unless
// the fiber is fresh), loads the plugin when the epoch is satisfied, and
// loops when dependencies drift during Apply. The scheduler lock must be
// held; nested setEpoch calls defer to the running transition.
func (f *Fiber) settle() {
	f.transitioning = true
	defer func() { f.transitioning = false }()
	for {
		if f.disposed {
			f.setState(Disposed)
			return
		}
		if f.epoch == epochInactive {
			if f.stateVal() == Pending {
				return
			}
			f.setState(Unloading)
			f.unload()
			if f.disposed {
				f.setState(Disposed)
				return
			}
			// The store is the resolved-dependency cache (the upstream
			// `_store`); it survives the unload and is refreshed per-name by
			// notify/checkImpl on the next provide.
			f.setState(Pending)
			return
		}
		// Epoch satisfied. Anything already loaded (or a partially applied
		// run from a drifted loop iteration) must be torn down first.
		if f.stateVal() != Pending {
			f.setState(Unloading)
			f.unload()
			if f.disposed {
				f.setState(Disposed)
				return
			}
		}
		prev := f.epoch
		f.setState(Loading)
		if err := f.runApply(); err != nil {
			f.smu.Lock()
			f.err = err
			f.smu.Unlock()
			f.setState(Failed)
			f.tree.log(slog.LevelError, "plugin failed", f.Name(), "error", err)
			return
		}
		// A plugin that disposed itself during Apply must not be marked
		// Active.
		if f.stateVal() != Loading {
			return
		}
		if f.epoch != prev {
			continue // dependencies drifted during Apply: roll back and redo
		}
		f.setState(Active)
		return
	}
}

// Plugin mounts a plugin onto the context as a child fiber. The returned
// fiber reaches Active, Failed or Pending (declared dependencies missing)
// before the call returns; use Wait to fetch the Apply error from another
// goroutine.
func (ctx *Context) Plugin(p *Plugin, config any) (*Fiber, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	if p == nil {
		return nil, errors.New("cordis: nil plugin")
	}
	t.seq++
	childCtx := &Context{root: ctx.root, parent: ctx, tree: t}
	stdCtx, cancelStd := context.WithCancel(ctx.fiber.stdCtx)
	f := &Fiber{
		uid:       t.seq,
		plugin:    p,
		config:    config,
		inject:    append([]string(nil), p.Inject...),
		store:     map[string]*impl{},
		epoch:     epochInactive,
		ctx:       childCtx,
		tree:      t,
		stdCtx:    stdCtx,
		cancelStd: cancelStd,
		state:     Pending,
		settled:   make(chan struct{}),
	}
	childCtx.fiber = f
	rt := t.runtimes[p]
	if rt == nil {
		rt = &Runtime{Plugin: p}
		t.runtimes[p] = rt
	}
	rt.Fibers = append(rt.Fibers, f)
	t.fibers = append(t.fibers, f)
	// The parent-owned disposer is registered before internal/plugin is
	// published, so listeners of the notification already see a fully-owned
	// child (upstream hardening patch #6).
	parentEntry := &disposerEntry{fn: func() error {
		f.disposeLocked()
		return nil
	}}
	f.parentEntry = parentEntry
	ctx.fiber.disposers = append(ctx.fiber.disposers, parentEntry)
	// The fiber-level std context cancellation runs after every per-effect
	// disposer (registered first, disposed last).
	f.disposers = append(f.disposers, &disposerEntry{fn: func() error {
		cancelStd()
		return nil
	}})
	// Publish before the dependency resolution and Apply, mirroring the JS
	// contract (internal/plugin fires from the fiber constructor, before the
	// refresh effect runs).
	childCtx.EmitRaw("internal/plugin", f)
	f.initialRefresh()
	return f, nil
}

// Effect registers a reversible side effect on the current fiber. The setup
// function runs immediately; the cleanup it returns runs when the fiber is
// unloaded (LIFO relative to other registrations). If setup returns an error,
// the registration is rolled back: the cleanup runs once and will not run
// again on unload.
func (ctx *Context) Effect(fn func() (func() error, error)) error {
	return ctx.effect(fn, false)
}

// EffectAsync is like Effect, but its cleanup runs concurrently with the
// other async cleanups during unload and is joined with a timeout. Async
// cleanups must not call context APIs (the scheduler is held while they run).
func (ctx *Context) EffectAsync(fn func() (func() error, error)) error {
	return ctx.effect(fn, true)
}

func (ctx *Context) effect(fn func() (func() error, error), async bool) error {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	f := ctx.fiber
	if !f.canRegister() {
		return ErrInactive
	}
	// The entry is registered before setup runs, so a disposal triggered
	// from inside setup still sees it (upstream hardening patch #6).
	entry := &disposerEntry{async: async}
	f.disposers = append(f.disposers, entry)
	cleanup, err := callSetup(fn)
	if err != nil {
		f.disposers = f.disposers[:len(f.disposers)-1]
		entry.removed.Store(true)
		if cleanup != nil {
			if cerr := runDisposer(cleanup); cerr != nil {
				f.tree.log(slog.LevelError, "effect rollback failed", f.Name(), "error", cerr)
			}
		}
		return err
	}
	entry.fn = cleanup
	return nil
}

// callSetup converts a setup panic into an error.
func callSetup(fn func() (func() error, error)) (cleanup func() error, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("effect setup panicked: %v", r)
		}
	}()
	return fn()
}
