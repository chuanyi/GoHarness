package cordis

import (
	"fmt"
	"log/slog"
)

// scopeKey identifies one service implementation slot: the service name plus
// the scope it lives in. The JS version keys its store by an isolate symbol;
// Go uses an explicit (name, scope) pair where scope ids are assigned by the
// tree (see Context.Isolate / Provide).
type scopeKey struct {
	name  string
	scope uint32
}

// impl is one provided service instance.
type impl struct {
	name  string
	value any
	fiber *Fiber
	check func() bool
}

// Provide registers a service under name in the current context's scope
// (the JS ctx.provide). Dependent plugins that inject the name stay PENDING
// until it appears and are torn down when it disappears. The returned
// disposer removes the service and cascades the unload of dependents.
//
// Providing twice in the same scope is an error. A nil value declares the
// slot without a usable instance; fill it later with Set.
func (ctx *Context) Provide(name string, value any, check func() bool) (func() error, error) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	f := ctx.fiber
	if !f.canRegister() {
		return nil, ErrInactive
	}
	if _, ok := t.iso[name]; !ok {
		t.isoSeq++
		t.iso[name] = t.isoSeq
	}
	key := scopeKey{name: name, scope: ctx.scopeID(name)}
	if old, ok := t.impls[key]; ok {
		return nil, fmt.Errorf("service %q has been registered at <%s>", name, old.fiber.Name())
	}
	im := &impl{name: name, value: value, fiber: f, check: check}
	t.impls[key] = im
	f.store[name] = im
	t.notify(name, key.scope)
	entry := &disposerEntry{fn: func() error {
		delete(t.impls, key)
		delete(f.store, name)
		t.notify(name, key.scope)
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

// Set assigns a value to an already-provided service slot. Only the fiber
// that provided the service may set it (the JS ctx.set contract).
func (ctx *Context) Set(name string, value any) error {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	key := scopeKey{name: name, scope: ctx.scopeID(name)}
	im, ok := t.impls[key]
	if !ok {
		return fmt.Errorf("cannot set property %q without provide", name)
	}
	if im.fiber != ctx.fiber {
		return fmt.Errorf("cannot set property %q in multiple fibers", name)
	}
	im.value = value
	return nil
}

// Get resolves a service by name in the current context's scope, with the
// JS ctx.get semantics: a global (scope-keyed) lookup that does not require
// the provider to be Active. Use it for optional dependencies; plugins that
// declare the service in Inject are gated so Get succeeds inside Apply.
func (ctx *Context) Get(name string) (any, bool) {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	key := scopeKey{name: name, scope: ctx.scopeID(name)}
	im, ok := t.impls[key]
	if !ok {
		return nil, false
	}
	return im.value, true
}

// GetAs is the typed form of Get.
func GetAs[T any](ctx *Context, name string) (T, bool) {
	var zero T
	v, ok := ctx.Get(name)
	if !ok {
		return zero, false
	}
	t, ok := v.(T)
	if !ok {
		return zero, false
	}
	return t, ok
}

// checkImpl refreshes one declared dependency of the fiber from the store.
// The scheduler lock must be held.
func (f *Fiber) checkImpl(name string) {
	key := scopeKey{name: name, scope: f.ctx.scopeID(name)}
	im, ok := f.tree.impls[key]
	if !ok {
		delete(f.store, name)
		return
	}
	if im.check != nil {
		ok, err := runCheck(im.check)
		if err != nil {
			im.fiber.tree.log(slog.LevelError, "service check failed", im.fiber.Name(), "service", name, "error", err)
		}
		if err != nil || !ok {
			delete(f.store, name)
			return
		}
	}
	f.store[name] = im
}

func runCheck(check func() bool) (ok bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("service check panicked: %v", r)
		}
	}()
	return check(), nil
}

// notify recomputes the dependencies of every fiber that injects name in
// the given scope (the JS reflect.notify default filter). The scheduler
// lock must be held.
func (t *tree) notify(name string, scope uint32) {
	for _, f := range t.fibers {
		if !contains(f.inject, name) {
			continue
		}
		if f.ctx.scopeID(name) != scope {
			continue
		}
		f.checkImpl(name)
		f.refresh()
	}
}

func contains(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

// MergeConfig merges config layers (the JS Config.merge / Object.assign
// semantics): map layers shallow-merge in order, later layers win on key
// conflicts; non-map layers let the last non-nil win. Typed merge
// strategies arrive with typed configs in M4.
func MergeConfig(configs ...any) any {
	var merged map[string]any
	var last any
	for _, c := range configs {
		switch m := c.(type) {
		case map[string]any:
			if merged == nil {
				merged = map[string]any{}
			}
			for k, v := range m {
				merged[k] = v
			}
		case nil:
		default:
			last = c
		}
	}
	if merged != nil {
		return merged
	}
	return last
}
