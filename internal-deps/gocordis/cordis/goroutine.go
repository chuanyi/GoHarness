package cordis

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// Go runs fn in a goroutine tracked by the current fiber. fn receives a
// context that is canceled when the fiber unloads (or when the goroutine
// fails, see below), and the unload joins the goroutine with asyncTimeout.
//
// If fn fails or panics, the effect is rolled back — its disposer (the
// cancel) runs immediately — and the error is logged; the fiber itself stays
// Active. This mirrors the upstream `task.catch(dispose)` + `logger.error`
// handling of async effect failures.
func (ctx *Context) Go(fn func(ctx context.Context) error) error {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	f := ctx.fiber
	if !f.canRegister() {
		return ErrInactive
	}
	cancelCtx, cancel := context.WithCancel(f.stdCtx)
	done := make(chan struct{})
	entry := &disposerEntry{
		async:  true,
		cancel: cancel, // fast phase: under the scheduler lock
		fn: func() error { // join phase: outside the lock
			select {
			case <-done:
				return nil
			case <-time.After(asyncTimeout):
				f.tree.log(slog.LevelError, "goroutine did not exit after cancellation", f.Name())
				return nil
			}
		},
	}
	f.disposers = append(f.disposers, entry)
	go func() {
		defer close(done)
		if err := callFn(f.tree, f.Name(), fn, cancelCtx); err != nil {
			f.tree.log(slog.LevelError, "tracked goroutine failed", f.Name(), "error", err)
			if entry.removed.CompareAndSwap(false, true) {
				cancel() // roll this effect back
			}
		}
	}()
	return nil
}

// callFn converts a panic into an error.
//
// On a panic we capture the runtime stack via runtime/debug.Stack so the
// fiber's log line carries the file:line where the deref (or whatever
// triggered the panic) actually occurred. Without this, the panic value
// alone (a bare `runtime error: invalid memory address or nil pointer
// dereference` for nil derefs) leaves operators guessing which
// goroutine's body tripped. The stack is logged via the tree's logger at
// the same level as the existing "tracked goroutine failed" message so
// operators see the location alongside the existing breadcrumb; the
// returned error keeps the original `%v` payload for any caller that
// already special-cases the panic string.
func callFn(tree *tree, fiberName string, fn func(ctx context.Context) error, ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			tree.log(slog.LevelError, "tracked goroutine panic stack", fiberName, "panic", fmt.Sprintf("%v", r), "stack", string(stack))
			err = fmt.Errorf("goroutine panicked: %v", r)
		}
	}()
	return fn(ctx)
}
