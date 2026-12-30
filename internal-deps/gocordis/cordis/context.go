package cordis

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
)

// ErrInactive is returned when a registration is attempted on an inactive
// context (a fiber that is unloading or disposed).
var ErrInactive = errors.New("cannot create effect on inactive context")

// State is the lifecycle state of a Fiber.
type State int

const (
	// Pending: the plugin is declared, but required services are not yet
	// available.
	Pending State = iota
	// Loading: Apply is running.
	Loading
	// Active: Apply completed.
	Active
	// Failed: Apply returned an error or panicked.
	Failed
	// Unloading: disposers are running.
	Unloading
	// Disposed: everything has been torn down.
	Disposed
)

func (s State) String() string {
	switch s {
	case Pending:
		return "pending"
	case Loading:
		return "loading"
	case Active:
		return "active"
	case Failed:
		return "failed"
	case Unloading:
		return "unloading"
	case Disposed:
		return "disposed"
	}
	return "unknown"
}

// Plugin is the unit of contribution. Every capability in a cordis
// application — services, listeners, sub-plugins — is contributed by a plugin
// mounted onto a Context.
type Plugin struct {
	// Name is optional display metadata used in diagnostics.
	Name string
	// Inject lists required services; the plugin stays Pending until all of
	// them are provided, and it is torn down and reloaded when they change.
	Inject []string
	// Validate, if set, checks the config before Apply runs (both at mount
	// and at Fiber.Update). A rejected config marks the fiber Failed at
	// mount, or leaves the running config untouched at Update. The upstream
	// equivalent is the StandardSchema Config on a plugin.
	Validate func(config any) error
	// Apply runs with the child context; returning an error marks the fiber
	// Failed (the equivalent of throwing in the JS version).
	Apply func(ctx *Context, config any) error
}

// tree is the shared state of one context tree: the scheduler lock, event
// hooks (typed per-mode and legacy raw), the service store, scope ids, the
// plugin registry, logging and the clock.
type tree struct {
	sched  *sched
	seq    uint64
	hookMu sync.Mutex            // raw hooks map and typed hook slices (see events.go)
	hooks  map[string][]*rawHook // legacy untyped events (framework internals)
	typed  map[string]*typedEvent

	// Logging: one fan-out handler (ring buffer + default slog handler +
	// exporters) and the clock for the timer helpers.
	ring    *ringHandler
	handler *multiHandler
	slog    *slog.Logger
	clock   Clock

	// Service store and scopes.
	impls  map[scopeKey]*impl
	iso    map[string]uint32 // default (root) scope id per service name
	isoSeq uint32
	labels map[string]uint32 // shared isolate labels

	// Plugin registry (all mounted fibers, grouped by plugin).
	fibers   []*Fiber
	runtimes map[*Plugin]*Runtime
}

// Context is a node of the plugin tree. Plugins receive the child context
// created for their fiber and register everything they contribute through it:
// sub-plugins (Plugin), services (Provide), effects (Effect/EffectAsync),
// listeners (On) and goroutines (Go). Contexts can be forked with a scoped
// view of services (Isolate) and a config overlay (Intercept).
type Context struct {
	root   *Context
	parent *Context
	fiber  *Fiber
	tree   *tree

	// iso holds per-name scope overrides for this context (set by Isolate);
	// nil means "inherit from the parent". Lookups walk up the chain and
	// fall back to the tree default table.
	iso map[string]uint32
	// intercept holds the config overlay contributed by this context.
	intercept map[string]any
}

// New creates a root context, the top of a plugin tree. The root fiber is
// always Active.
func New() *Context {
	t := &tree{
		sched:    newSched(),
		hooks:    map[string][]*rawHook{},
		typed:    map[string]*typedEvent{},
		impls:    map[scopeKey]*impl{},
		iso:      map[string]uint32{},
		labels:   map[string]uint32{},
		runtimes: map[*Plugin]*Runtime{},
		clock:    realClock{},
	}
	t.ring = newRingHandler(1024)
	t.handler = newMultiHandler(defaultHandler{}, t.ring)
	t.slog = slog.New(t.handler)
	ctx := &Context{tree: t}
	ctx.root = ctx
	ctx.fiber = &Fiber{
		uid:     0,
		ctx:     ctx,
		tree:    t,
		stdCtx:  context.Background(),
		store:   map[string]*impl{},
		state:   Active,
		settled: make(chan struct{}),
	}
	return ctx
}

// Root returns the tree's root context.
func (ctx *Context) Root() *Context { return ctx.root }

// Parent returns the context this one was forked from (nil for the root).
func (ctx *Context) Parent() *Context { return ctx.parent }

// Fiber returns the fiber that owns this context.
func (ctx *Context) Fiber() *Fiber { return ctx.fiber }

// Std returns the stdlib context bound to this fiber. It is canceled when the
// fiber is unloaded, so goroutines derived from it die with their plugin.
func (ctx *Context) Std() context.Context { return ctx.fiber.stdCtx }

// Dispose tears down this context's fiber (the whole subtree).
func (ctx *Context) Dispose() error { return ctx.fiber.Dispose() }

// Registry reports the mounted plugins of this tree.
func (ctx *Context) Registry() *Registry { return &Registry{tree: ctx.tree} }

// scopeID resolves the scope this context sees for a service name. The
// scheduler lock must be held.
func (ctx *Context) scopeID(name string) uint32 {
	for c := ctx; c != nil; c = c.parent {
		if id, ok := c.iso[name]; ok {
			return id
		}
	}
	return ctx.tree.iso[name]
}

// Isolate forks a child context in which the named service has its own
// scope: a provide in this subtree shadows the outer one and is invisible
// outside (the JS ctx.isolate with a fresh label).
func (ctx *Context) Isolate(name string) *Context {
	return ctx.forkIsolate(name, "", true)
}

// IsolateShared is Isolate with an explicit label: subtrees forked with the
// same label share one scope for the named service, so their provides are
// mutually visible.
func (ctx *Context) IsolateShared(name, label string) *Context {
	return ctx.forkIsolate(name, label, false)
}

func (ctx *Context) forkIsolate(name, label string, fresh bool) *Context {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	var scope uint32
	if fresh {
		t.isoSeq++
		scope = t.isoSeq
	} else if id, ok := t.labels[label]; ok {
		scope = id
	} else {
		t.isoSeq++
		scope = t.isoSeq
		t.labels[label] = scope
	}
	child := *ctx
	child.parent = ctx
	iso := make(map[string]uint32, len(ctx.iso)+1)
	maps.Copy(iso, ctx.iso)
	iso[name] = scope
	child.iso = iso
	return &child
}

// Intercept adds a service-config overlay for the subtree: ResolveConfig
// merges the chain from the root down to this context (the JS ctx.intercept
// + Service[resolveConfig] semantics).
func (ctx *Context) Intercept(name string, config any) *Context {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	child := *ctx
	child.parent = ctx
	ic := make(map[string]any, len(ctx.intercept)+1)
	maps.Copy(ic, ctx.intercept)
	ic[name] = config
	child.intercept = ic
	return &child
}

// ResolveConfig merges the intercept chain for name from the root down to
// this context, with base first and head last (the JS Service[resolveConfig]
// layering: base < intercepted configs < head). See MergeConfig for merge
// semantics.
func (ctx *Context) ResolveConfig(name string, base, head any) any {
	t := ctx.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	var chain []*Context
	for c := ctx; c != nil; c = c.parent {
		chain = append(chain, c)
	}
	var configs []any
	if base != nil {
		configs = append(configs, base)
	}
	for _, c := range slices.Backward(chain) {
		if cfg, ok := c.intercept[name]; ok {
			configs = append(configs, cfg)
		}
	}
	if head != nil {
		configs = append(configs, head)
	}
	return MergeConfig(configs...)
}

// ScopeFilter returns an event filter admitting listeners whose context
// shares the current scope for name (the JS Service[filter] default). Use it
// with EmitScoped to keep events inside an isolated subtree.
func (ctx *Context) ScopeFilter(name string) func(*Context) bool {
	t := ctx.tree
	t.sched.Lock()
	scope := ctx.scopeID(name)
	t.sched.Unlock()
	return func(h *Context) bool {
		t.sched.Lock()
		defer t.sched.Unlock()
		return h.scopeID(name) == scope
	}
}

// log keeps the package's internal log call sites uniform: every framework
// log line goes through the tree's fan-out handler (ring buffer, default
// slog handler, exporters) with the fiber attribute attached.
func (t *tree) log(level slog.Level, msg string, fiber string, attrs ...any) {
	args := append([]any{"fiber", fiber}, attrs...)
	t.slog.Log(nil, level, msg, args...)
}
