package todo

// Plugin mount for the todo subsystem.
//
// Mirrors core/session-title/plugin.go and core/compaction-basic/plugin.go:
// init() registers the factory with the loader; boot/register.go blank-imports
// the package; cordis.yml decides whether it is actually mounted.
//
// dsh parity (packages/todo/tool-todo/src/index.ts apply() + invariant.ts):
//   - one tool registration (todo_write) on ctx.tools
//   - per-deployment config: allowParallelInProgress (default true)
//   - the package also exports an invariant companion in dsh; go-harness has
//     no runtime-diagnostics/invariants seam yet, so the shape checks live in
//     invariant.go as soft listeners (Logger.Warn) that the plugin installs
//     when the package is mounted.

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/core/tools"
)

func init() { loader.Register("tool-todo", Plugin()) }

// Config is the todo tool's deployment configuration (dsh Config schema).
type Config struct {
	// AllowParallelInProgress lets several todos carry status:in_progress at
	// once; dsh default true. The single-active policy (false) tightens this
	// to "at most one in_progress" — the tool body rejects a list with
	// more, the invariant remains silent on the rule (a log written under
	// the parallel policy must replay under single-active too).
	AllowParallelInProgress bool
}

// Plugin returns the cordis plugin factory for the todo subsystem.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-todo",
		Inject: []string{"tools", "sessions"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, config any) error {
	cfg, err := resolveConfig(config)
	if err != nil {
		return err
	}
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("tool-todo: tools service missing")
	}
	if _, ok := ctx.Get("sessions"); !ok {
		return fmt.Errorf("tool-todo: sessions service missing")
	}

	// Register the tool. Register installs the fiber-scoped disposer.
	if err := Register(ctx, toolls, cfg.AllowParallelInProgress); err != nil {
		return fmt.Errorf("tool-todo: register todo_write: %w", err)
	}

	// Install the soft invariant listeners. go-harness has no
	// runtime-diagnostics/invariants seam, so the
	// companion degrades to Logger.Warn. The listeners still run on every
	// event so a corrupted log surfaces loudly the next time the session is
	// touched.
	if err := installInvariant(ctx); err != nil {
		return fmt.Errorf("tool-todo: install invariant: %w", err)
	}

	return nil
}

// installInvariant wires the session/created + session/event listeners. The
// session/event listener runs under the tree-wide scheduler lock (gocordis
// pattern; see core/session-title/service.go onEvent comment) — both checks
// are O(1): a map lookup and a single trace advance.
func installInvariant(ctx *cordis.Context) error {
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	if _, err := cordis.On(ctx, session.SessionCreated, func(p session.CreatedPayload) {
		// Seed the trace from the new session's events (the freshly created
		// session has none, but seedTrace handles empty safely).
		seedTrace(p.Session)
	}); err != nil {
		return err
	}
	if _, err := cordis.On(ctx, session.SessionEvent, func(p session.EventPayload) {
		// The EventPayload carries SessionID + Event; we need the Session
		// for the trace (which the session/event listener does not pass).
		// The store lookup is O(1) and safe under the scheduler lock.
		var sess *session.Session
		if store != nil {
			sess, _ = store.Get(p.SessionID)
		}
		if sess == nil {
			// No live session (e.g. the event arrived just after disposal);
			// nothing to validate.
			return
		}
		tr := traceFor(sess)
		// Validate shape only on todo/write; advance the trace on every
		// event so turn boundaries stay accurate.
		if p.Event.Type == WriteEventType {
			if msg := validateShape(p.Event.Data); msg != "" {
				ctx.Logger().Warn("todo: invariant violation",
					"session", p.SessionID, "seq", p.Event.Seq, "msg", msg)
				return
			}
		}
		// Turn trace: a todo/write outside any open turn is also a violation
		// (dsh invariant.ts validateEvent's second clause). We check that
		// here so the model gets the same diagnostic it would under dsh's
		// runtime-diagnostics seam.
		if p.Event.Type == WriteEventType && !tr.open {
			ctx.Logger().Warn("todo: invariant violation",
				"session", p.SessionID, "seq", p.Event.Seq,
				"msg", "todo/write appended outside any open turn")
			return
		}
		advanceTrace(tr, p.Event)
	}); err != nil {
		return err
	}
	if _, err := cordis.On(ctx, session.SessionDisposed, func(p session.DisposedPayload) {
		ForgetSession(p.SessionID)
		ForgetTrace(p.SessionID)
	}); err != nil {
		return err
	}
	return nil
}

// resolveConfig parses the loader config map (dsh Config: { allowParallelInProgress }).
func resolveConfig(config any) (Config, error) {
	cfg := Config{AllowParallelInProgress: true}
	m, ok := config.(map[string]any)
	if !ok {
		return cfg, nil
	}
	if v, ok := m["allowParallelInProgress"].(bool); ok {
		cfg.AllowParallelInProgress = v
	}
	return cfg, nil
}
