// Settings service for subagent model selection (dsh
// @deepseek-ai/dsh-tool-subagent/src/model-selection-settings.ts).
//
// Wires the user-facing `subagent-model-selection` namespace into the
// settings service when one is mounted. tool-subagent (Phase B) calls
// `Current()` to sample the opt-in when each top-level Session is
// composed; the snapshot is then frozen into the Session via the
// projection unit in state.go.

package subagentmodelselection

import (
	"errors"
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/settings"
)

// ServiceName is the cordis service key (dsh `ctx.subagentModelSelection`).
const ServiceName = "subagentModelSelection"

// Settings is the user-overridable settings shape (dsh
// SubagentModelSelectionSettings).
type Settings struct {
	Enabled       bool                `json:"enabled"`
	AllowedModels []AllowedModelRoute `json:"allowedModels"`
}

// Config is the composition entry (dsh Config). The shipped defaults
// disable model selection — bundle profiles can opt in.
type Config struct {
	Enabled       bool
	AllowedModels []AllowedModelRoute
}

// Service is the ctx service "subagentModelSelection" (dsh
// SubagentModelSelectionConfig). All reads go through Current so
// post-write consumers see fresh values without a registration rebuild.
type Service struct {
	mu    sync.Mutex
	base  Settings
	scope *settings.Scope
}

// Plugin returns the cordis plugin factory. Name matches the dsh name
// (`subagent-model-selection-settings`) so loader/cordis.yml rows can
// reference it directly.
//
// No Inject: the settings service is optional. The Apply probes for it
// via cordis.GetAs and degrades to composition-entry mode when absent
// (mirrors agent-default-model's pattern).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:  "subagent-model-selection-settings",
		Apply: apply,
	}
}

func apply(ctx *cordis.Context, cfg any) error {
	conf, err := resolveConfig(cfg)
	if err != nil {
		return err
	}
	svc := &Service{base: Settings(conf)}
	if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
		return err
	}
	if s, ok := cordis.GetAs[*settings.Service](ctx, "settings"); ok {
		if err := svc.installSection(ctx, s); err != nil {
			return fmt.Errorf("subagent-model-selection: settings: %w", err)
		}
	}
	return nil
}

func init() { loader.Register("subagent-model-selection-settings", Plugin()) }

// resolveConfig decodes the loader config map. Missing config falls back
// to the dsh defaults (enabled=false, allowedModels=[]).
func resolveConfig(cfg any) (Config, error) {
	c := Config{}
	if cfg == nil {
		return c, nil
	}
	m, ok := cfg.(map[string]any)
	if !ok {
		return c, errors.New("subagent-model-selection-settings: config must be a map")
	}
	if v, ok := m["enabled"].(bool); ok {
		c.Enabled = v
	}
	if arr, ok := m["allowedModels"].([]any); ok {
		routes, err := parseAllowedModels(arr)
		if err != nil {
			return c, err
		}
		c.AllowedModels = routes
	}
	return c, nil
}

// parseAllowedModels converts a JSON-decoded []any (each entry a
// map[string]any with provider/model strings) into typed routes.
func parseAllowedModels(arr []any) ([]AllowedModelRoute, error) {
	out := make([]AllowedModelRoute, 0, len(arr))
	for i, e := range arr {
		rec, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("subagent-model-selection: allowedModels[%d] must be an object", i)
		}
		provider, _ := rec["provider"].(string)
		model, _ := rec["model"].(string)
		if provider == "" || model == "" {
			return nil, fmt.Errorf(
				"subagent-model-selection: allowedModels[%d] requires non-empty provider and model",
				i,
			)
		}
		out = append(out, AllowedModelRoute{Provider: provider, Model: model})
	}
	return out, nil
}

// installSection wires the settings namespace (dsh settings.installSection).
// SaveSelection and Current route through the live namespace snapshot
// (scope.Get) so synchronous reads always reflect the latest committed
// write.
func (s *Service) installSection(ctx *cordis.Context, svc *settings.Service) error {
	scope, err := svc.Register(ctx, SettingsNamespace, settings.RegisterOptions{
		Base: s.baseAsMap(),
		// Schema must round-trip through the browser
		// SettingsSchemaService.rehydrate; without a type field schemastery
		// throws and the frontend try/catch silently rolls the value back
		// (CLAUDE.md §2). Per-field validation runs through
		// validateSettingsValue on the Go side.
		Schema: settings.AnySettingsSchema(),
		Validate: func(value map[string]any) error {
			return validateSettingsValue(value)
		},
	})
	if err != nil {
		return err
	}
	if _, err := svc.ImportRenamed(SettingsNamespace, formerSettingsNamespace); err != nil {
		svc.LogWarn(err)
	}
	s.mu.Lock()
	s.scope = scope
	s.mu.Unlock()
	return nil
}

// baseAsMap renders the composition entry as the settings.Base payload.
// The user section overlays this layer on read.
func (s *Service) baseAsMap() map[string]any {
	out := map[string]any{
		"enabled": s.base.Enabled,
	}
	if len(s.base.AllowedModels) == 0 {
		out["allowedModels"] = []any{}
		return out
	}
	arr := make([]any, 0, len(s.base.AllowedModels))
	for _, r := range s.base.AllowedModels {
		arr = append(arr, map[string]any{"provider": r.Provider, "model": r.Model})
	}
	out["allowedModels"] = arr
	return out
}

// Current returns the detached selection preference (dsh current()). Reads
// the live settings namespace when mounted; otherwise returns the
// composition entry. The returned slice is a fresh copy — callers may
// retain it without watching for later edits.
func (s *Service) Current() Settings {
	s.mu.Lock()
	scope := s.scope
	base := s.base
	s.mu.Unlock()
	if scope != nil {
		if parsed, ok := decodeSettingsValue(scope.Get()); ok {
			return parsed
		}
	}
	out := Settings{Enabled: base.Enabled}
	out.AllowedModels = append([]AllowedModelRoute(nil), base.AllowedModels...)
	return out
}

// Policy returns the route-selection authority captured for one
// delegation definition. Returns nil when selection is disabled — pure
// inheritance is the only path (dsh session-controller's
// subagentModelSelectionPolicy + recordSubagentModelSelection pattern).
func (s *Service) Policy() *ModelSelectionPolicy {
	cur := s.Current()
	if !cur.Enabled {
		return nil
	}
	if len(cur.AllowedModels) == 0 {
		return nil
	}
	routes := make([]AllowedModelRoute, len(cur.AllowedModels))
	copy(routes, cur.AllowedModels)
	return &ModelSelectionPolicy{Routes: routes}
}

// SaveSelection writes the complete selection preference (dsh pattern:
// the settings section is the source of truth; this is the typed entry
// point). Without a settings provider it is a no-op so a deployment that
// does not persist settings still loads.
func (s *Service) SaveSelection(next Settings) error {
	s.mu.Lock()
	scope := s.scope
	s.mu.Unlock()
	if scope == nil {
		return nil
	}
	payload := map[string]any{
		"enabled": next.Enabled,
	}
	if len(next.AllowedModels) == 0 {
		payload["allowedModels"] = []any{}
	} else {
		arr := make([]any, 0, len(next.AllowedModels))
		for _, r := range next.AllowedModels {
			arr = append(arr, map[string]any{"provider": r.Provider, "model": r.Model})
		}
		payload["allowedModels"] = arr
	}
	return scope.Replace(payload, nil)
}

// validateSettingsValue is the settings-layer validator (dsh
// schema + custom check). It rejects malformed entries at registration /
// write time and an enabled-but-empty route list as a logic error.
func validateSettingsValue(value map[string]any) error {
	parsed, ok := decodeSettingsValue(value)
	if !ok {
		return errors.New("subagent-model-selection: malformed settings value")
	}
	if err := ValidateAllowedModelRoutes(parsed.AllowedModels); err != nil {
		return err
	}
	if parsed.Enabled && len(parsed.AllowedModels) == 0 {
		return errors.New("subagent-model-selection: enabled selection requires at least one allowed model")
	}
	return nil
}

// decodeSettingsValue reads a settings snapshot map and returns the typed
// Settings. The boolean is false when the value is absent (untyped nil)
// or structurally broken; callers fall back to the composition entry.
func decodeSettingsValue(value map[string]any) (Settings, bool) {
	if value == nil {
		return Settings{}, false
	}
	out := Settings{}
	if v, ok := value["enabled"].(bool); ok {
		out.Enabled = v
	}
	if arr, ok := value["allowedModels"].([]any); ok {
		routes, err := parseAllowedModels(arr)
		if err != nil {
			return Settings{}, false
		}
		out.AllowedModels = routes
	}
	return out, true
}
