package agentpresets

import (
	"fmt"

	"gocordis/cordis"

	"go-harness/core/settings"
)

// AgentPresetSettings is the user-overridable slice of the namespace
// (dsh AgentPresetSettings). Both fields optional — defaults match dsh.
type AgentPresetSettings struct {
	Default              string `json:"default"`
	ModeSelectionEnabled bool   `json:"modeSelectionEnabled"`
}

// installSettingsIfPresent installs the "agent-presets" settings
// namespace when the settings service is mounted. dsh parity:
// AgentPresetSettingsSchema with `default` (preset id override) and
// `modeSelectionEnabled` (toggle subagent model picker).
//
// Wired in dsh v0.1.5-rc.2 (was a no-op stub before — see migration
// §10.4 follow-ups). The Service consumes Default through a live
// getter when an entry needs to fall back to the user's chosen preset.
func installSettingsIfPresent(ctx *cordis.Context, svc *Service) {
	settingsSvc, ok := cordis.GetAs[*settings.Service](ctx, "settings")
	if !ok {
		return
	}
	scope, err := settingsSvc.Register(ctx, SettingsNamespace, settings.RegisterOptions{
		Base: map[string]any{
			"default":              "",
			"modeSelectionEnabled": true,
		},
		// Schema must round-trip through the browser
		// SettingsSchemaService.rehydrate; without a type field schemastery
		// throws "unsupported type \"undefined\"" and the frontend try/catch
		// silently rolls the value back. Per-field validation runs through
		// validateAgentPresetSettings on the Go side (CLAUDE.md §2).
		Schema:   settings.AnySettingsSchema(),
		Validate: validateAgentPresetSettings,
	})
	if err != nil {
		// Register failures on a user-facing namespace are visible in
		// settings.describe — surface to the boot log so the wiring
		// regression isn't silent (matches the audit-pair pattern from
		// CLAUDE.md §1 layer 2).
		ctx.Logger().Warn("agent-presets: settings install failed",
			"error", err.Error())
		return
	}
	svc.mu.Lock()
	svc.settingsScope = scope
	svc.mu.Unlock()
}

// validateAgentPresetSettings rejects a malformed user section.
func validateAgentPresetSettings(v map[string]any) error {
	if v == nil {
		return fmt.Errorf("agent-presets: settings section is empty")
	}
	if s, ok := v["default"].(string); ok {
		// Empty string is allowed (means "no override"); non-empty values
		// are checked against the discovered roster at read time, not here.
		_ = s
	}
	if raw, present := v["modeSelectionEnabled"]; present {
		switch raw.(type) {
		case bool:
			// ok
		default:
			return fmt.Errorf("agent-presets: modeSelectionEnabled must be a boolean")
		}
	}
	return nil
}
