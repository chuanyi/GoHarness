package searchdeepseek

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/credentials"
	settingssvc "go-harness/core/settings"
	"go-harness/core/web"
)

// SettingsNamespace is the per-provider settings namespace (dsh
// WEB_SEARCH_DEEPSEEK_SETTINGS_NAMESPACE). Frontend wiring exposes this
// to the official settings UI; the plugin owns its own schema/validate
// and apiproxy tolerates the duplicate registration.
const SettingsNamespace = "web-search-deepseek"

// init registers the provider plugin; boot/register.go blank-imports.
func init() { loader.Register("web-search-deepseek", Plugin()) }

// Config is the loader-supplied configuration. All fields are optional
// and fall back to the package-level defaults.
type Config struct {
	APIKeyEnv  string
	BaseURL    string
	Model      string
	APIVersion string
	MaxTokens  int
	MaxUses    int
}

// resolveConfig decodes the loader config map with defaults.
func resolveConfig(config any) (Config, error) {
	c := Config{
		APIKeyEnv:  "DEEPSEEK_API_KEY",
		BaseURL:    DefaultBaseURL,
		Model:      DefaultModel,
		APIVersion: DefaultAPIVersion,
		MaxTokens:  DefaultMaxTokens,
		MaxUses:    DefaultMaxUses,
	}
	m, ok := config.(map[string]any)
	if !ok || m == nil {
		return c, nil
	}
	if v, ok := m["apiKeyEnv"].(string); ok && v != "" {
		c.APIKeyEnv = v
	}
	if v, ok := m["baseURL"].(string); ok && v != "" {
		c.BaseURL = v
	}
	if v, ok := m["model"].(string); ok && v != "" {
		c.Model = v
	}
	if v, ok := m["apiVersion"].(string); ok && v != "" {
		c.APIVersion = v
	}
	if v, ok := m["maxTokens"].(int); ok && v > 0 {
		c.MaxTokens = v
	}
	if v, ok := m["maxUses"].(int); ok && v > 0 {
		c.MaxUses = v
	}
	if err := assertPositiveInteger("maxTokens", c.MaxTokens); err != nil {
		return c, err
	}
	if err := assertPositiveInteger("maxUses", c.MaxUses); err != nil {
		return c, err
	}
	return c, nil
}

// assertPositiveInteger ensures a cap is strictly positive.
func assertPositiveInteger(name string, v int) error {
	if v <= 0 {
		return fmt.Errorf("web-search-deepseek: %s must be a positive integer", name)
	}
	return nil
}

// Plugin mounts the DeepSeek search provider onto the seam.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "web-search-deepseek",
		Inject: []string{"web", "settings"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			webRt, ok := web.Of(ctx)
			if !ok {
				return fmt.Errorf("web-search-deepseek: web service missing")
			}
			// The atomic.Pointer holds the current effective Options.
			// Each call reads a fresh snapshot via Load; settings writes
			// are applied by the Watch callback so concurrent searches
			// never see torn writes.
			current := &atomic.Pointer[Options]{}
			current.Store(buildOptions(cfg, ""))
			// Settings namespace registration: we declare Inject:
			// ["web","settings"] above so the settings service is
			// guaranteed to be present, but we still look it up via
			// ctx.Get so a future refactor that drops settings from
			// the inject list does not break Apply. apiproxy separately
			// registers the same namespace and tolerates the duplicate
			// (settings-controller installNamespaces logs Debug when
			// the namespace is already present).
			settingsSvc, _ := cordis.GetAs[*settingssvc.Service](ctx, "settings")
			if settingsSvc != nil {
				if scope, rerr := settingsSvc.Register(ctx, SettingsNamespace, settingssvc.RegisterOptions{
					Defaults: map[string]any{
						"apiKeyEnv":  cfg.APIKeyEnv,
						"baseURL":    cfg.BaseURL,
						"model":      cfg.Model,
						"apiVersion": cfg.APIVersion,
						"maxTokens":  cfg.MaxTokens,
						"maxUses":    cfg.MaxUses,
					},
					Applies:  "live",
					Schema:   deepseekSettingsSchema(),
					Validate: validateDeepseekSettings,
				}); rerr == nil && scope != nil {
					scope.Watch(func(next, _ map[string]any) {
						current.Store(buildOptionsFromSettings(cfg, next))
					})
				}
				// Register failure (duplicate registration, etc.) is
				// tolerated: settings-controller's wireNamespaces loop
				// installs the same namespace on its own and the
				// frontend-facing schema/validate stay consistent.
			}
			provider := NewDeepSeekSearchProvider(
				func() Options {
					opts := *current.Load()
					// Re-read the env var lazily each call so the
					// SearchBaseURLEnv override is honored without a
					// settings write.
					if v := os.Getenv(SearchBaseURLEnv); v != "" {
						opts.BaseURL = v
					}
					return opts
				},
				makeKeyResolver(ctx),
			)
			disposer := webRt.RegisterSearchProvider(provider)
			if err := ctx.Effect(func() (func() error, error) {
				return func() error {
					disposer()
					return nil
				}, nil
			}); err != nil {
				return fmt.Errorf("web-search-deepseek: register effect: %w", err)
			}
			return nil
		},
	}
}

// buildOptions wraps the resolved Config + literal API key into Options.
func buildOptions(cfg Config, literalKey string) *Options {
	return &Options{
		APIKey:     literalKey,
		APIKeyEnv:  cfg.APIKeyEnv,
		BaseURL:    cfg.BaseURL,
		Model:      cfg.Model,
		APIVersion: cfg.APIVersion,
		MaxTokens:  cfg.MaxTokens,
		MaxUses:    cfg.MaxUses,
	}
}

// buildOptionsFromSettings overlays the user-written settings section
// over the registration defaults. Missing fields fall back to the
// registration defaults (validateDeepseekSettings ensures the section
// is internally consistent).
func buildOptionsFromSettings(defaults Config, section map[string]any) *Options {
	opts := Options{
		APIKeyEnv:  defaults.APIKeyEnv,
		BaseURL:    defaults.BaseURL,
		Model:      defaults.Model,
		APIVersion: defaults.APIVersion,
		MaxTokens:  defaults.MaxTokens,
		MaxUses:    defaults.MaxUses,
	}
	if section == nil {
		return &opts
	}
	if v, ok := section["apiKeyEnv"].(string); ok && v != "" {
		opts.APIKeyEnv = v
	}
	if v, ok := section["baseURL"].(string); ok && v != "" {
		opts.BaseURL = v
	}
	if v, ok := section["model"].(string); ok && v != "" {
		opts.Model = v
	}
	if v, ok := section["apiVersion"].(string); ok && v != "" {
		opts.APIVersion = v
	}
	if v, ok := section["maxTokens"].(int); ok && v > 0 {
		opts.MaxTokens = v
	}
	if v, ok := section["maxUses"].(int); ok && v > 0 {
		opts.MaxUses = v
	}
	return &opts
}

// makeKeyResolver returns a credential resolver that consults the
// credentials service first, then os.Getenv. Mirrors llm-deepseek's
// adapter pattern. A credentials service absent falls back to env-only
// resolution.
func makeKeyResolver(ctx *cordis.Context) func(context.Context, string) (string, bool) {
	return func(_ context.Context, env string) (string, bool) {
		if value, _, ok := credentials.Resolve(ctx, env); ok && value != "" {
			return value, true
		}
		if v := os.Getenv(env); v != "" {
			return v, true
		}
		return "", false
	}
}

// deepseekSettingsSchema is the schemastery wire shape ({uid, refs})
// for the web-search-deepseek namespace. The frontend renders the
// section against this; missing fields fall back to the registration
// Defaults.
func deepseekSettingsSchema() map[string]any {
	return map[string]any{
		"uid": 1,
		"refs": map[string]any{
			"1": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"apiKeyEnv":  2,
					"baseURL":    3,
					"model":      4,
					"apiVersion": 5,
					"maxTokens":  6,
					"maxUses":    7,
				},
			},
			"2": map[string]any{"type": "string"},
			"3": map[string]any{"type": "string"},
			"4": map[string]any{"type": "string"},
			"5": map[string]any{"type": "string"},
			"6": map[string]any{"type": "number", "min": 1, "step": 1},
			"7": map[string]any{"type": "number", "min": 1, "step": 1},
		},
	}
}

// validateDeepseekSettings rejects structurally invalid sections at
// registration and write time. Empty sections are accepted and fall
// back to registration defaults.
//
// Numeric fields accept int / int64 / float64 / float32 because the
// two write paths disagree on the wire scalar type: encoding/json
// unmarshals numbers as float64, yaml.v3 preserves them as int.
// Cold-start Load then runs Validate against a yaml-derived int
// while a JSON Write later runs it against float64; rejecting
// either path silently breaks persistence (CLAUDE.md §1 row 3).
// The float64 path is only accepted when the value is integral —
// dsh's schemastery schema has `step: 1` and the Anthropic wire
// rejects fractional max_tokens; the Validate here mirrors both.
func validateDeepseekSettings(value map[string]any) error {
	for _, key := range []string{"maxTokens", "maxUses"} {
		v, ok := value[key]
		if !ok {
			continue
		}
		var n float64
		switch x := v.(type) {
		case int:
			n = float64(x)
		case int64:
			n = float64(x)
		case float64:
			n = x
		case float32:
			n = float64(x)
		default:
			return fmt.Errorf("web-search-deepseek: %s must be a positive integer", key)
		}
		if n <= 0 {
			return fmt.Errorf("web-search-deepseek: %s must be a positive integer", key)
		}
		if n != float64(int64(n)) {
			return fmt.Errorf("web-search-deepseek: %s must be a whole integer, got %v", key, n)
		}
	}
	for _, key := range []string{"apiKeyEnv", "baseURL", "model", "apiVersion"} {
		v, ok := value[key]
		if !ok {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("web-search-deepseek: %s must be a string", key)
		}
		if s == "" {
			return fmt.Errorf("web-search-deepseek: %s must not be empty", key)
		}
	}
	return nil
}
