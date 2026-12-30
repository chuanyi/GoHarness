package tokenmeter

// Plugin mount for token-meter. Registers two fold units on the
// session-projection registry: `tokenUsage` + `contextBreakdown`.
// The host `llm` service is OPTIONAL — when absent, units still
// install; estimate-only consumers (e.g. tests, metering tools)
// simply lose the per-step usage accumulation but keep the
// heuristic composition.

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

func init() { loader.Register(PluginName, Plugin()) }

// PluginName is the cordis plugin name.
const PluginName = "token-meter"

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"sessionProjections", "sessions"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	registry, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		// Degraded: this plugin contributes no value without the
		// registry. Mount it anyway (skip) so its absence in dev
		// does not break the bundle.
		ctx.Logger().Warn("token-meter: sessionProjections missing; skipping unit registration",
			"plugin", PluginName)
		return nil
	}
	if _, ok := ctx.Get("sessions"); !ok {
		ctx.Logger().Warn("token-meter: sessions missing; skipping unit registration",
			"plugin", PluginName)
		return nil
	}
	if _, err := registry.Register(TokenUsageProjectionDef()); err != nil {
		ctx.Logger().Warn("token-meter: register tokenUsage unit", "error", err.Error())
	}
	if _, err := registry.Register(ContextBreakdownProjectionDef()); err != nil {
		ctx.Logger().Warn("token-meter: register contextBreakdown unit", "error", err.Error())
	}
	if _, err := registry.Register(ContextPressureProjectionDef()); err != nil {
		ctx.Logger().Warn("token-meter: register contextPressure unit", "error", err.Error())
	}
	// markSessionReferences keeps the `session` import live for
	// future expansion (e.g. an explicit onChanged listener that
	// pushes a fallback UI snapshot when no usage has been reported).
	_ = session.SessionEvent
	return nil
}
