// Package agentdefaultmodel is the Go port of
// @deepseek-ai/dsh-agent-default-model: the deployment's default model
// selection shared by Agent entry points.
//
// Without a settings provider, the composition entry is the only source:
// currentSelection() returns it forever. When a settings provider is
// mounted, agent-default-model installs a settings namespace and reads the
// latest user section live; saveSelection() then persists. The composition
// entry stays the base layer below the user section.
//
// A typical entry point reads CurrentSelection() when it creates an agent
// without explicit Provider/Model/ReasoningEffort. Wiring that lookup into
// the AgentFactory is a follow-up; the package ships the read/write API
// the entry point will consult.
package agentdefaultmodel

import (
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/settings"
)

// ServiceName is the cordis service key
// (dsh: `agentDefaultModel`).
const ServiceName = "agentDefaultModel"

// SettingsNamespace is the settings section this plugin owns
// (dsh AGENT_DEFAULT_MODEL_SETTINGS_NAMESPACE).
const SettingsNamespace = "agent-default-model"

// Selection is the detached selection returned to entry points (dsh
// AgentDefaultModelSettings projected to ModelSelection).
type Selection struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

// Config is the composition entry (dsh Config).
type Config struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Settings is the user-overridable settings shape (dsh AgentDefaultModelSettings).
type Settings struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

// Plugin is the registered Plugin (dsh: name 'agent-default-model', inject []).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "agent-default-model",
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			svc := &Service{
				base: Settings{Provider: cfg.Provider, Model: cfg.Model},
			}
			if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
				return err
			}
			// Optional settings integration: if a settings service is
			// already mounted, install the namespace; otherwise the
			// service simply answers from the composition entry (dsh
			// ctx.inject semantics: skip the section install when settings
			// absent).
			if s, ok := cordis.GetAs[*settings.Service](ctx, "settings"); ok {
				if err := svc.installSection(ctx, s); err != nil {
					return fmt.Errorf("agent-default-model: settings: %w", err)
				}
			}
			return nil
		},
	}
}

func init() { loader.Register("agent-default-model", Plugin()) }

// resolveConfig decodes the loader config map.
func resolveConfig(config any) (Config, error) {
	if config == nil {
		return Config{}, fmt.Errorf("agent-default-model: config is required (provider, model)")
	}
	m, ok := config.(map[string]any)
	if !ok {
		return Config{}, fmt.Errorf("agent-default-model: config must be a map")
	}
	c := Config{}
	if v, ok := m["provider"].(string); ok {
		c.Provider = v
	}
	if v, ok := m["model"].(string); ok {
		c.Model = v
	}
	if c.Provider == "" || c.Model == "" {
		return Config{}, fmt.Errorf("agent-default-model: provider and model are required (got provider=%q model=%q)", c.Provider, c.Model)
	}
	return c, nil
}

// Service is the ctx service "agentDefaultModel" (dsh
// AgentDefaultModelConfig). All reads go through CurrentSelection so
// post-write consumers see fresh values without a registration rebuild.
type Service struct {
	base Settings

	mu    sync.Mutex
	scope *settings.Scope
}

// installSection wires the settings namespace (dsh settings.installSection).
// SaveSelection and CurrentSelection route through the live namespace
// snapshot (scope.Get) so synchronous reads always reflect the latest
// committed write.
func (s *Service) installSection(ctx *cordis.Context, svc *settings.Service) error {
	scope, err := svc.Register(ctx, SettingsNamespace, settings.RegisterOptions{
		Base: map[string]any{
			"provider": s.base.Provider,
			"model":    s.base.Model,
		},
		// Schema must round-trip through the browser
		// SettingsSchemaService.rehydrate; without a type field schemastery
		// throws "unsupported type \"undefined\"" and the frontend try/catch
		// silently rolls the value back. Per-field validation runs through
		// validateSettings on the Go side (CLAUDE.md §2).
		Schema:   settings.AnySettingsSchema(),
		Validate: validateSettings,
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.scope = scope
	s.mu.Unlock()
	return nil
}

// validateSettings rejects a malformed user section at registration / write
// time (dsh schema; the Go adaptation enforces required strings).
func validateSettings(v map[string]any) error {
	if v == nil {
		return fmt.Errorf("agent-default-model: settings section is empty")
	}
	p, _ := v["provider"].(string)
	m, _ := v["model"].(string)
	if p == "" || m == "" {
		return fmt.Errorf("agent-default-model: provider and model are required (got provider=%q model=%q)", p, m)
	}
	return nil
}

// CurrentSelection returns the detached selection (dsh
// AgentDefaultModelConfig.currentSelection). Reads the live settings
// namespace when mounted; otherwise returns the composition entry.
func (s *Service) CurrentSelection() Selection {
	s.mu.Lock()
	scope := s.scope
	s.mu.Unlock()
	if scope != nil {
		if resolved := cloneSettings(scope.Get()); resolved != nil {
			return Selection{
				Provider:        resolved.Provider,
				Model:           resolved.Model,
				ReasoningEffort: resolved.ReasoningEffort,
			}
		}
	}
	return Selection{Provider: s.base.Provider, Model: s.base.Model}
}

// Configured reports an exact current setting, excluding the synthetic fallback.
func (s *Service) Configured(provider, model string) bool {
	if s == nil || provider == "" || model == "" {
		return false
	}
	sel := s.CurrentSelection()
	return sel.Provider == provider && sel.Model == model
}

// SessionDefault is the shared fallback for the catalog and ordinary agents.
// An unavailable configured pair stays visible. Never pick a catalog neighbor.
func (s *Service) SessionDefault() Selection {
	if s != nil {
		if sel := s.CurrentSelection(); sel.Provider != "" && sel.Model != "" {
			return sel
		}
	}
	return Selection{Provider: "deepseek-official", Model: "deepseek-flash"}
}

// SaveSelection writes the complete selection (dsh
// AgentDefaultModelConfig.saveSelection). Without a settings provider it
// is a no-op so a deployment that does not persist settings still loads.
func (s *Service) SaveSelection(next Selection) error {
	s.mu.Lock()
	scope := s.scope
	s.mu.Unlock()
	if scope == nil {
		return nil
	}
	// Whole-section replace (dsh replace — wholesale).
	payload := map[string]any{
		"provider": next.Provider,
		"model":    next.Model,
	}
	if next.ReasoningEffort != "" {
		payload["reasoningEffort"] = next.ReasoningEffort
	}
	return scope.Replace(payload, nil)
}

// cloneSettings converts a resolved snapshot map back into a Settings value
// (dsh selection() helper).
func cloneSettings(v map[string]any) *Settings {
	if v == nil {
		return nil
	}
	out := &Settings{}
	if s, ok := v["provider"].(string); ok {
		out.Provider = s
	}
	if s, ok := v["model"].(string); ok {
		out.Model = s
	}
	if s, ok := v["reasoningEffort"].(string); ok {
		out.ReasoningEffort = s
	}
	if out.Provider == "" && out.Model == "" {
		return nil
	}
	return out
}
