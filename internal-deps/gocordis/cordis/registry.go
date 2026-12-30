package cordis

import (
	"errors"
	"slices"
)

// Runtime is the shared state of all fibers mounted from one Plugin. The
// upstream registry dedupes mounts by plugin identity: mounting the same
// plugin twice creates two fibers sharing one runtime, and removing the
// plugin disposes all of them.
type Runtime struct {
	Plugin *Plugin
	// Fibers is the live view of the runtime's fibers (guarded by the
	// scheduler lock).
	Fibers []*Fiber
}

// Registry tracks the mounted plugins of a context tree.
type Registry struct {
	tree *tree
}

// Size returns the number of mounted plugins (distinct runtimes).
func (r *Registry) Size() int {
	t := r.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	return len(t.runtimes)
}

// Get returns the runtime for a mounted plugin.
func (r *Registry) Get(p *Plugin) (*Runtime, bool) {
	t := r.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	rt, ok := t.runtimes[p]
	return rt, ok
}

// Delete disposes every fiber mounted from the plugin and drops its runtime
// (the JS registry.delete semantics).
func (r *Registry) Delete(p *Plugin) error {
	t := r.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	rt, ok := t.runtimes[p]
	if !ok {
		return nil
	}
	// Clone first: disposeLocked mutates rt.Fibers as fibers tear down.
	clone := slices.Clone(rt.Fibers)
	errs := make([]error, len(clone))
	for i, f := range clone {
		errs[i] = f.disposeLocked()
	}
	return errors.Join(errs...)
}
