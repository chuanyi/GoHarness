package planmode

// Companion invariant for the plan-mode package (dsh
// packages/plan/plan-mode/src/invariant.ts): validates one
// `plan/mode` event before it reaches the durable log.
//
// The invariant is "plan/mode carries a boolean active state".
// plan/mode is a standalone whole-value event: an idle selection
// commits between turns and a mid-turn selection commits at the
// step boundary, so no turn-enclosure relation exists — only the
// payload shape is checkable.
//
// Three listening surfaces (dsh invariant.ts:29-41):
//
//  1. seed-all-sessions at registration time (replay validation).
//  2. session/created for new sessions.
//  3. internal/dispatch on every session event (real-time guard).
//
// A violation throws an *invariants.InvariantError whose
// PackageName matches the package's reserved name
// ("@deepseek-ai/dsh-plan-mode") — the error is the audit
// signal; production does not panic-stop on the failure.

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/runtime-diagnostics/invariants"
	"go-harness/core/session"
)

// PackageName is the reservation key (dsh
// @deepseek-ai/dsh-plan-mode). go-harness uses the same string
// for parity — companion errors report this exact name.
const PackageName = "@deepseek-ai/dsh-plan-mode"

// CompanionName is the cordis companion plugin name (dsh
// 'plan-mode-invariant'). Loaded via the boot loader's
// blank-import; not user-facing.
const CompanionName = "plan-mode-invariant"

// validateEvent is the dsh validateEvent at packages/plan/plan-mode/
// src/invariant.ts:20-26. Only `plan/mode` events are checked;
// every other event type passes through.
func validateEvent(event session.Event, fail invariants.InvariantFailure) {
	if event.Type != SessionEventType {
		return
	}
	active, ok := activeField(event.Data)
	if !ok || !isBool(active) {
		fail("plan/mode carries invalid active state; expected a boolean")
	}
}

// activeField pulls the `active` field out of event.Data. The
// data is losslessjson.Value (== any); we accept both the
// post-Unmarshal shape (map[string]any) and the post-Validate
// shape (any-typed).
func activeField(data any) (any, bool) {
	m, ok := data.(map[string]any)
	if !ok {
		return nil, false
	}
	v, present := m["active"]
	return v, present
}

// isBool rejects strings, numbers, and nil — only true/false pass.
// (Go's type switch would also reject json.Number; the dynamic
// shape here is explicit for readability.)
func isBool(v any) bool {
	_, ok := v.(bool)
	return ok
}

// register installs the companion into the registry. Returns the
// disposer so the loader can register/unregister on fiber
// reload. The installer's Inject list declares the session
// dependency (mirrors dsh invariant.ts:{ inject: ['sessions'] }).
func register(ctx *cordis.Context, registry *invariants.Registry) (func(), error) {
	return registry.Register(PackageName, invariants.InstallerFunc{
		InjectList: []string{"sessions"},
		Fn: func(child *cordis.Context, fail invariants.InvariantFailure) {
			install(child, fail)
		},
	})
}

// install wires the three listening surfaces. Mirrors dsh
// invariant.ts install: function expression with a captured
// `fail`.
func install(ctx *cordis.Context, fail invariants.InvariantFailure) {
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	seed := func(sess *session.Session) {
		if sess == nil {
			return
		}
		for _, ev := range sess.Events() {
			validateEvent(ev, fail)
		}
	}
	// 1. Seed existing sessions at registration time (replay
	//    validation — catches historic .jsonl.zst files loaded
	//    on resume that violate the invariant).
	if store != nil {
		for _, sess := range store.List() {
			seed(sess)
		}
	}
	// 2. New sessions get the seed on session/created.
	if dispose, err := cordis.OnWithOptions(ctx, session.SessionCreated,
		cordis.ListenerOptions{Global: true},
		func(p session.CreatedPayload) {
			seed(p.Session)
		}); err != nil {
		ctx.Logger().Warn("plan-mode-invariant: subscribe session/created", "error", err.Error())
	} else {
		_ = ctx.Effect(func() (func() error, error) {
			return func() error { dispose(); return nil }, nil
		})
	}
	// 3. Every session event goes through validateEvent.
	if dispose, err := cordis.OnWithOptions(ctx, session.InternalDispatch,
		cordis.ListenerOptions{Global: true},
		func(p session.DispatchPayload) {
			validateEvent(p.Event, fail)
		}); err != nil {
		ctx.Logger().Warn("plan-mode-invariant: subscribe session/internal-dispatch", "error", err.Error())
	} else {
		_ = ctx.Effect(func() (func() error, error) {
			return func() error { dispose(); return nil }, nil
		})
	}
}

// Companion returns the cordis companion plugin factory. The
// Apply reads the registry off the parent context (the
// invariants service must be provided before this companion
// loads; cordis Inject on PluginName handles the ordering).
//
// Loaded via boot/register.go blank-import — see
// boot/register.go's plan-mode-invariant companion line.
func Companion() *cordis.Plugin {
	return &cordis.Plugin{
		Name: CompanionName,
		// Inject: invariants must be available so we can register
		// ourselves; sessions must be available so the seed loop
		// and the session/created listener have something to
		// walk.
		Inject: []string{invariants.ServiceName, "sessions"},
		Apply: func(ctx *cordis.Context, _ any) error {
			reg, ok := cordis.GetAs[*invariants.Registry](ctx, invariants.ServiceName)
			if !ok {
				// Invariants disabled or not mounted — skip the
				// companion install silently. Companion is a
				// passive check; not failing here keeps the
				// invariants feature opt-in.
				ctx.Logger().Debug("plan-mode-invariant: registry unavailable; skipping companion")
				return nil
			}
			dispose, err := register(ctx, reg)
			if err != nil {
				return err
			}
			_ = ctx.Effect(func() (func() error, error) {
				return func() error {
					dispose()
					return nil
				}, nil
			})
			return nil
		},
	}
}

// init registers the companion plugin with the loader. The
// invariant companion is a separate PluginName from the main
// plan-mode PluginName so the cordis loader can mount them
// independently. cordis.yml must list both (or rely on the
// loader's auto-load for plan-mode-invariant — both are in
// the same package so the loader will resolve both from a
// single blank-import of core/plan-mode).
func init() { loader.Register(CompanionName, Companion()) }
