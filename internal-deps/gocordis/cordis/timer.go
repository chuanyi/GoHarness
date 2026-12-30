package cordis

import "time"

// Timer helpers mirror the upstream cordis-plugin-timer surface, inlined in
// the core package because the upstream mixes them onto the context anyway
// (ctx.timeout etc. via ctx.mixin). Every pending timer is an effect:
// unloading the fiber cancels it, so a disposed plugin never fires. Timer
// callbacks run under the scheduler lock — they must not block.

// Timeout calls fn once after d (upstream ctx.timeout). The returned
// disposer cancels it early; unloading the fiber cancels it automatically.
func (ctx *Context) Timeout(d time.Duration, fn func()) (func() error, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	f := ctx.fiber
	timer := t.clock.AfterFunc(d, func() {
		t.sched.Lock()
		defer t.sched.Unlock()
		fn()
	})
	entry := &disposerEntry{fn: func() error {
		timer.Stop()
		return nil
	}}
	f.disposers = append(f.disposers, entry)
	return func() error {
		t.sched.Lock()
		defer t.sched.Unlock()
		if !entry.removed.CompareAndSwap(false, true) {
			return nil
		}
		return entry.fn()
	}, nil
}

// Interval calls fn every d until the fiber unloads or the disposer runs
// (upstream ctx.interval). A tick whose fiber got disposed between firing
// and acquiring the scheduler is dropped.
func (ctx *Context) Interval(d time.Duration, fn func()) (func() error, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	f := ctx.fiber
	var timer Timer
	timer = t.clock.AfterFunc(d, func() {
		t.sched.Lock()
		defer t.sched.Unlock()
		if timer == nil { // stopped from the disposer while waiting for the lock
			return
		}
		fn()
		timer.Reset(d)
	})
	entry := &disposerEntry{fn: func() error {
		timer.Stop()
		timer = nil
		return nil
	}}
	f.disposers = append(f.disposers, entry)
	return func() error {
		t.sched.Lock()
		defer t.sched.Unlock()
		if !entry.removed.CompareAndSwap(false, true) {
			return nil
		}
		return entry.fn()
	}, nil
}

// Throttled is a leading-edge throttle with a trailing call (the upstream
// ctx.throttle default): the first Call fires immediately, further calls
// inside the window are collapsed, and if any arrived during the window,
// one trailing call fires when it ends.
type Throttled struct {
	ctx      *Context
	fn       func()
	d        time.Duration
	last     time.Time
	timer    Timer
	entry    *disposerEntry
	disposed bool
}

// Throttle wraps fn so it fires at most once per window d. Call and Dispose
// must only race with other scheduler-locked code; they serialize on the
// tree scheduler.
func (ctx *Context) Throttle(fn func(), d time.Duration) (*Throttled, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	th := &Throttled{ctx: ctx, fn: fn, d: d}
	th.entry = &disposerEntry{fn: func() error {
		th.stop()
		return nil
	}}
	ctx.fiber.disposers = append(ctx.fiber.disposers, th.entry)
	return th, nil
}

// Call invokes the throttled function, subject to the window.
func (th *Throttled) Call() {
	t := th.ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if th.disposed {
		return
	}
	now := t.clock.Now()
	if now.Sub(th.last) >= th.d {
		th.last = now
		th.fn()
		return
	}
	if th.timer == nil {
		th.timer = t.clock.AfterFunc(th.d-now.Sub(th.last), func() {
			t.sched.Lock()
			defer t.sched.Unlock()
			th.timer = nil
			th.last = t.clock.Now()
			if !th.disposed {
				th.fn()
			}
		})
	}
}

// Dispose cancels the throttle; the trailing call never fires afterwards.
func (th *Throttled) Dispose() error {
	t := th.ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !th.entry.removed.CompareAndSwap(false, true) {
		return nil
	}
	return th.entry.fn()
}

func (th *Throttled) stop() {
	th.disposed = true
	if th.timer != nil {
		th.timer.Stop()
		th.timer = nil
	}
}

// Debounced collapses a burst of calls into one invocation after a quiet
// period d (the upstream ctx.debounce).
type Debounced struct {
	ctx      *Context
	fn       func()
	d        time.Duration
	timer    Timer
	entry    *disposerEntry
	disposed bool
}

// Debounce wraps fn so it fires once, d after the last Call.
func (ctx *Context) Debounce(fn func(), d time.Duration) (*Debounced, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !ctx.fiber.canRegister() {
		return nil, ErrInactive
	}
	db := &Debounced{ctx: ctx, fn: fn, d: d}
	db.entry = &disposerEntry{fn: func() error {
		db.stop()
		return nil
	}}
	ctx.fiber.disposers = append(ctx.fiber.disposers, db.entry)
	return db, nil
}

// Call resets the quiet-period timer.
func (db *Debounced) Call() {
	t := db.ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if db.disposed {
		return
	}
	if db.timer != nil {
		db.timer.Stop()
	}
	db.timer = t.clock.AfterFunc(db.d, func() {
		t.sched.Lock()
		defer t.sched.Unlock()
		db.timer = nil
		if !db.disposed {
			db.fn()
		}
	})
}

// Dispose cancels the debounce; the pending call never fires afterwards.
func (db *Debounced) Dispose() error {
	t := db.ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if !db.entry.removed.CompareAndSwap(false, true) {
		return nil
	}
	return db.entry.fn()
}

func (db *Debounced) stop() {
	db.disposed = true
	if db.timer != nil {
		db.timer.Stop()
		db.timer = nil
	}
}
