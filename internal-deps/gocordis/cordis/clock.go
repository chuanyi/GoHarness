package cordis

import "time"

// Clock abstracts time for the timer helpers (Timeout, Interval, Throttle,
// Debounce), injectable for tests via SetClock — the Go replacement for the
// upstream fake-timer test hooks. The zero value is a real clock.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, fn func()) Timer
}

// Timer is the subset of *time.Timer the timer helpers use; it lets fake
// clocks implement scheduled callbacks without time.Sleep.
type Timer interface {
	Stop() bool
	Reset(d time.Duration) bool
}

// realClock is the default clock backed by the time package.
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, fn func()) Timer {
	return time.AfterFunc(d, fn)
}

// SetClock replaces the tree's clock. Call it before any timer helper is
// used (typically right after New, in tests).
func (ctx *Context) SetClock(c Clock) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	t.clock = c
}
