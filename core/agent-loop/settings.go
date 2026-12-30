// Settings namespace for the agent-loop plugin (dsh
// @deepseek-ai/dsh-agent-loop AGENT_LOOP_SETTINGS_NAMESPACE = "agent-loop").
//
// Carries the user-overridable `maxParallelToolCalls` knob. The Factory
// reads the live value through a getter on each tool group; the namespace
// is registered when the settings service is mounted (composition-time
// probe, mirrors agent-default-model's pattern).
//
// dsh parity:
//   - schema: { maxParallelToolCalls: int >= 1 }
//   - default: dsh's DEFAULT_MAX_PARALLEL_TOOL_CALLS (currently 8)
//   - the Go adapter refuses 0 or negatives via resolveMaxParallelToolCalls

package agentloop

import (
	"fmt"

	"gocordis/cordis"

	"go-harness/core/settings"
)

// SettingsNamespace is the dsh settings key for this plugin.
const SettingsNamespace = "agent-loop"

// defaultMaxParallelToolCalls mirrors dsh's DEFAULT_MAX_PARALLEL_TOOL_CALLS.
// Mirrored here to keep the agent-loop package self-contained; if the dsh
// constant moves the Go side moves with it.
const defaultMaxParallelToolCalls = 8

// Settings is the user-overridable settings shape (dsh AgentLoopSettings).
type Settings struct {
	MaxParallelToolCalls int `json:"maxParallelToolCalls"`
}

// resolveMaxParallelToolCalls mirrors dsh's resolveMaxParallelToolCalls:
// refuses 0 / negatives (the schema also enforces this, but keeping the
// rule in one place lets a rejected write leave the running scheduler on
// its last good cap instead of failing at the next tool group).
func resolveMaxParallelToolCalls(v int) int {
	if v <= 0 {
		return defaultMaxParallelToolCalls
	}
	return v
}

// installSettings wires the agent-loop settings namespace if the settings
// service is mounted. Called from Plugin.Apply after the Factory is built;
// a missing settings service leaves the namespace un-installed (the Factory
// keeps answering from its composition entry, same dsh behavior).
func (f *Factory) installSettings(ctx *cordis.Context) error {
	svc, ok := cordis.GetAs[*settings.Service](ctx, "settings")
	if !ok {
		return nil
	}
	base := Settings{MaxParallelToolCalls: defaultMaxParallelToolCalls}
	if f.legacyMaxSteps > 0 {
		// legacyMaxSteps opted in: keep defaults conservative (serial).
		base.MaxParallelToolCalls = 1
	}
	scope, err := svc.Register(ctx, SettingsNamespace, settings.RegisterOptions{
		Base: map[string]any{
			"maxParallelToolCalls": base.MaxParallelToolCalls,
		},
		// Schema must round-trip through the browser
		// SettingsSchemaService.rehydrate; without a type field schemastery
		// throws "unsupported type \"undefined\"" and the frontend try/catch
		// silently rolls the value back. Per-field validation runs through
		// validateAgentLoopSettings on the Go side (CLAUDE.md §2).
		Schema:   settings.AnySettingsSchema(),
		Validate: validateAgentLoopSettings,
	})
	if err != nil {
		return fmt.Errorf("agent-loop: settings: %w", err)
	}
	f.settingsScope = scope
	f.maxParallelToolCalls = func() int {
		v := scope.Get()
		if v == nil {
			return resolveMaxParallelToolCalls(0)
		}
		n, _ := v["maxParallelToolCalls"].(int)
		if n == 0 {
			if f, ok := v["maxParallelToolCalls"].(float64); ok {
				n = int(f)
			}
		}
		return resolveMaxParallelToolCalls(n)
	}
	return nil
}

// validateAgentLoopSettings rejects a malformed user section at registration
// / write time. Schema also enforces this; the Go side stays defensive.
func validateAgentLoopSettings(v map[string]any) error {
	if v == nil {
		return fmt.Errorf("agent-loop: settings section is empty")
	}
	n, ok := v["maxParallelToolCalls"].(int)
	if !ok {
		// Cold-start YAML load may surface a float64 — accept both per
		// CLAUDE.md §4 (JSON path writes float64; yaml.v3 reads int).
		if f, ok := v["maxParallelToolCalls"].(float64); ok {
			n = int(f)
		} else {
			return fmt.Errorf("agent-loop: maxParallelToolCalls must be a positive integer")
		}
	}
	if n <= 0 {
		return fmt.Errorf("agent-loop: maxParallelToolCalls must be a positive integer (got %d)", n)
	}
	return nil
}
