package cordis_test

// M3 timer tests: timeout/interval/throttle/debounce semantics on an
// injected fake clock, and the lifecycle guarantee that unloading a fiber
// cancels its pending timers (the upstream "Context 销毁时自动清理").

import (
	"sync"
	"testing"
	"time"

	"gocordis/cordis"
)

// fakeClock is a manual clock: time only moves via Advance, which fires due
// timers in deadline order (callbacks run outside the clock lock, so they
// may re-schedule safely).
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	seq    int
}

type fakeTimer struct {
	c        *fakeClock
	deadline time.Time
	fn       func()
	stopped  bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(0, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, fn func()) cordis.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	t := &fakeTimer{c: c, deadline: c.now.Add(d), fn: fn}
	c.timers = append(c.timers, t)
	return t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	end := c.now.Add(d)
	for {
		// Find the earliest unstopped timer due before end.
		idx := -1
		for i, t := range c.timers {
			if !t.stopped && !t.deadline.After(end) {
				if idx == -1 || t.deadline.Before(c.timers[idx].deadline) {
					idx = i
				}
			}
		}
		if idx == -1 {
			c.now = end
			break
		}
		t := c.timers[idx]
		t.stopped = true // one-shot; Interval resets itself inside fn
		c.now = t.deadline
		fn := t.fn
		c.mu.Unlock()
		fn() // outside the clock lock: callbacks take the scheduler lock
		c.mu.Lock()
	}
	c.mu.Unlock()
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	t.stopped = false
	t.deadline = t.c.now.Add(d)
	return true
}

// Timeout fires once after the delay.
func TestTimeoutFiresOnce(t *testing.T) {
	ctx := cordis.New()
	clock := newFakeClock()
	ctx.SetClock(clock)
	hits := 0
	if _, err := ctx.Timeout(10*time.Millisecond, func() { hits++ }); err != nil {
		t.Fatal(err)
	}
	clock.Advance(10 * time.Millisecond)
	clock.Advance(50 * time.Millisecond)
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
}

// Timeout is canceled by the early disposer and by fiber unload.
func TestTimeoutCanceled(t *testing.T) {
	ctx := cordis.New()
	clock := newFakeClock()
	ctx.SetClock(clock)
	hits := 0
	dispose, err := ctx.Timeout(10*time.Millisecond, func() { hits++ })
	if err != nil {
		t.Fatal(err)
	}
	if err := dispose(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(20 * time.Millisecond)
	if hits != 0 {
		t.Fatalf("hits after early dispose = %d, want 0", hits)
	}

	f := mount(t, ctx, &cordis.Plugin{
		Name: "timed",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Timeout(10*time.Millisecond, func() { hits++ })
			return err
		},
	})
	if err := f.Dispose(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(20 * time.Millisecond)
	if hits != 0 {
		t.Fatalf("hits after unload = %d, want 0 (pending timers must be canceled)", hits)
	}
}

// Interval ticks every d until disposed.
func TestIntervalTicksUntilDisposed(t *testing.T) {
	ctx := cordis.New()
	clock := newFakeClock()
	ctx.SetClock(clock)
	hits := 0
	dispose, err := ctx.Interval(10*time.Millisecond, func() { hits++ })
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(10 * time.Millisecond)
	clock.Advance(10 * time.Millisecond)
	if hits != 2 {
		t.Fatalf("hits after two periods = %d, want 2", hits)
	}
	if err := dispose(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(50 * time.Millisecond)
	if hits != 2 {
		t.Fatalf("hits after dispose = %d, want 2", hits)
	}
}

// Throttle: leading edge fires immediately, calls inside the window are
// collapsed, and a trailing call fires at the window end.
func TestThrottleLeadingAndTrailing(t *testing.T) {
	ctx := cordis.New()
	clock := newFakeClock()
	ctx.SetClock(clock)
	hits := 0
	th, err := ctx.Throttle(func() { hits++ }, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	th.Call() // leading edge
	th.Call()
	th.Call() // collapsed
	if hits != 1 {
		t.Fatalf("hits in window = %d, want 1 (leading only)", hits)
	}
	clock.Advance(10 * time.Millisecond) // trailing
	if hits != 2 {
		t.Fatalf("hits after window = %d, want 2 (trailing)", hits)
	}
	// The window restarts at the trailing fire: another full window must
	// pass before the next leading call.
	clock.Advance(10 * time.Millisecond)
	th.Call() // outside the window again: leading
	if hits != 3 {
		t.Fatalf("hits after new call = %d, want 3", hits)
	}
	if err := th.Dispose(); err != nil {
		t.Fatal(err)
	}
}

// Throttle dispose cancels the pending trailing call.
func TestThrottleDisposeCancelsTrailing(t *testing.T) {
	ctx := cordis.New()
	clock := newFakeClock()
	ctx.SetClock(clock)
	hits := 0
	th, err := ctx.Throttle(func() { hits++ }, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	th.Call() // leading: 1
	th.Call() // schedules trailing
	if err := th.Dispose(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(20 * time.Millisecond)
	if hits != 1 {
		t.Fatalf("hits after dispose = %d, want 1", hits)
	}
}

// Debounce collapses a burst into one call after the quiet period.
func TestDebounceQuietPeriod(t *testing.T) {
	ctx := cordis.New()
	clock := newFakeClock()
	ctx.SetClock(clock)
	hits := 0
	db, err := ctx.Debounce(func() { hits++ }, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	db.Call()
	clock.Advance(6 * time.Millisecond)
	db.Call() // resets the timer
	clock.Advance(6 * time.Millisecond)
	if hits != 0 {
		t.Fatalf("hits before the quiet period elapsed = %d, want 0", hits)
	}
	clock.Advance(10 * time.Millisecond)
	if hits != 1 {
		t.Fatalf("hits after quiet period = %d, want 1", hits)
	}
	// A later burst fires again.
	db.Call()
	clock.Advance(10 * time.Millisecond)
	if hits != 2 {
		t.Fatalf("hits after second burst = %d, want 2", hits)
	}
	if err := db.Dispose(); err != nil {
		t.Fatal(err)
	}
}
