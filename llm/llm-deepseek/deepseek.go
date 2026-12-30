// Package deepseek is the DeepSeek official endpoint adapter (the Go port of
// @deepseek-ai/dsh-llm-deepseek): an OpenAI-compatible chat/completions
// client with SSE streaming, registered under the route "deepseek-official".
package deepseek

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/credentials"
	settingssvc "go-harness/core/settings"
	"go-harness/llm/llm"
	"go-harness/llm/openaicompat"
)

// Provider is the registered provider route (dsh: deepseek-official).
const Provider = "deepseek-official"

// Defaults mirror the dsh plugin constants.
const (
	DefaultBaseURL         = "https://api.deepseek.com"
	DefaultAPIKeyEnv       = "DEEPSEEK_API_KEY"
	DefaultReasoningEffort = "high"
	DefaultMaxTokens       = 256000
	// DefaultContextWindow is the advisory combined request+response capacity
	// reported by ResolveModel. The route forwards arbitrary model ids, so
	// this is a display/pressure hint, not a hard limit. Mirrors dsh
	// DEFAULT_CONTEXT_WINDOW (1,000,000) so V41 Flash / V4 Flash / V4 Pro
	// all advertise the same combined capacity as the upstream default.
	DefaultContextWindow = 1000000
	// EffortNone is the endpoint's id for "do not reason".
	EffortNone = "none"
)

// normalizeReasoningEffort maps a recorded effort id onto one the endpoint
// accepts. The harness-internal "off" sentinel becomes "none" — DeepSeek has
// a real off-variant, so this route disables reasoning explicitly instead of
// omitting the field. Earlier builds advertised "off" as a selectable id and
// forwarded it raw, which the endpoint rejects outright (400, unknown
// variant), so any session or settings file that recorded it kept failing
// every request until this mapping existed.
//
// Unknown ids pass through unchanged: the route forwards arbitrary models,
// and a newer endpoint variant must not need an adapter release.
func normalizeReasoningEffort(effort string) string {
	if effort == openaicompat.EffortOff {
		return EffortNone
	}
	return effort
}

// Config mirrors the dsh llm-deepseek Config (Phase 1 subset).
type Config struct {
	APIKeyEnv string
	BaseURL   string
	Thinking  string // enabled | disabled
	// ReasoningEffort is one of the ladder in catalog.go
	// (none|minimal|low|medium|high|xhigh|max); the legacy "off" is accepted
	// and normalized to "none".
	ReasoningEffort string
	MaxTokens       int
	// Models is the optional advisory display catalog. nil = ship the default
	// list; an explicit empty slice disables model discovery (dsh contract).
	Models []llm.ModelInfo
}

// resolveConfig decodes a loader config map into Config with defaults.
func resolveConfig(config any) (Config, error) {
	c := Config{
		APIKeyEnv:       DefaultAPIKeyEnv,
		BaseURL:         DefaultBaseURL,
		ReasoningEffort: DefaultReasoningEffort,
		MaxTokens:       DefaultMaxTokens,
	}
	if config == nil {
		return c, nil
	}
	m, ok := config.(map[string]any)
	if !ok {
		return c, fmt.Errorf("llm-deepseek: config must be a map")
	}
	if v, ok := m["apiKeyEnv"].(string); ok && v != "" {
		c.APIKeyEnv = v
	}
	if v, ok := m["baseURL"].(string); ok && v != "" {
		c.BaseURL = strings.TrimRight(v, "/")
	}
	if v, ok := m["thinking"].(string); ok {
		c.Thinking = v
	}
	if v, ok := m["reasoningEffort"].(string); ok {
		c.ReasoningEffort = v
	}
	if v, ok := m["maxTokens"].(int); ok {
		c.MaxTokens = v
	}
	if raw, present := m["models"]; present {
		models, err := parseModels(raw)
		if err != nil {
			return c, err
		}
		c.Models = models
	}
	return c, nil
}

// parseModels admits the optional `models` config list: display entries for
// the advisory catalog. A present-but-empty list disables discovery.
func parseModels(raw any) ([]llm.ModelInfo, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("llm-deepseek: config `models` must be a list")
	}
	out := make([]llm.ModelInfo, 0, len(list))
	for _, item := range list {
		e, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("llm-deepseek: each `models` entry must be a map")
		}
		id, _ := e["id"].(string)
		if id == "" {
			return nil, fmt.Errorf("llm-deepseek: each `models` entry needs a non-empty `id`")
		}
		name, _ := e["name"].(string)
		if name == "" {
			name = id
		}
		desc, _ := e["description"].(string)
		out = append(out, llm.ModelInfo{
			Provider: Provider, ID: id, Name: name, Description: desc,
			InputModalities: []string{llm.ModalityText},
		})
	}
	return out, nil
}

// keyResolver resolves an api-key environment-variable name to its value.
// Returns ok=false when the reference is unconfigured everywhere.
type keyResolver func(env string) (value string, ok bool)

// Adapter streams DeepSeek chat completions.
type Adapter struct {
	client     *http.Client
	config     Config
	resolveKey keyResolver
}

// NewAdapter builds an adapter with the resolved config. A nil resolveKey
// falls back to os.Getenv (the pre-credentials behavior).
func NewAdapter(config Config, resolveKey keyResolver) *Adapter {
	if resolveKey == nil {
		resolveKey = func(env string) (string, bool) {
			v := os.Getenv(env)
			return v, v != ""
		}
	}
	return &Adapter{
		client:     &http.Client{Timeout: 10 * time.Minute},
		config:     config,
		resolveKey: resolveKey,
	}
}

func init() { loader.Register("llm-deepseek", Plugin()) }

// SettingsNamespace is the user-facing settings section that mirrors the
// dsh @deepseek-ai/dsh-llm-deepseek Config shape. The frontend's Models
// page addresses the whole section as the provider's profile
// (settingsPath: []).
const SettingsNamespace = "llm-deepseek"

// Plugin registers the deepseek-official route on the llm runtime and
// declares it as a configurable provider pointing at the
// `llm-deepseek` settings namespace (dsh: plugin name 'llm-deepseek',
// inject ['llm']).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "llm-deepseek",
		Inject: []string{"llm"},
		Validate: func(config any) error {
			_, err := resolveConfig(config)
			return err
		},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			rt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return fmt.Errorf("llm-deepseek: llm service not found")
			}
			// Per-request credential resolution through the credentials seam
			// (dsh: adapters resolve references per request). Falls back to
			// os.Getenv when no provider is mounted. Re-resolved on every
			// Stream call, so a rotated key needs no restart.
			reg, err := rt.RegisterAdapter([]string{Provider}, NewAdapter(cfg, func(env string) (string, bool) {
				if v, _, ok := credentials.Resolve(ctx, env); ok {
					return v, true
				}
				if v := os.Getenv(env); v != "" {
					return v, true
				}
				return "", false
			}))
			if err != nil {
				return err
			}
			dirReg, err := rt.RegisterConfigurableProviders([]llm.ConfigurableProvider{{
				Provider:     Provider,
				DisplayName:  "DeepSeek",
				SettingsNs:   SettingsNamespace,
				SettingsPath: []string{},
				Declared:     false,
			}})
			if err != nil {
				_ = reg.Disposer()
				return fmt.Errorf("llm-deepseek: configurable providers: %w", err)
			}
			// Best-effort settings namespace install: the plugin still works
			// when no settings service is mounted (credentials stay
			// env-only then). Duplicate registration is benign — log only.
			if settingsSvc, ok := cordis.GetAs[*settingssvc.Service](ctx, "settings"); ok {
				if _, err := settingsSvc.Register(ctx, SettingsNamespace, settingssvc.RegisterOptions{
					Defaults: map[string]any{
						"apiKeyEnv":       cfg.APIKeyEnv,
						"baseURL":         cfg.BaseURL,
						"thinking":        cfg.Thinking,
						"reasoningEffort": cfg.ReasoningEffort,
						"maxTokens":       cfg.MaxTokens,
						"models":          defaultModelsForSchema(cfg.Models),
					},
					Applies:  "live",
					Schema:   deepseekSettingsSchema(),
					Validate: validateDeepseekSettings,
				}); err != nil {
					ctx.Logger().Warn("llm-deepseek: settings namespace register", "err", err)
				}
			}
			adapterDispose := reg.Disposer
			directoryDispose := dirReg.Dispose
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					_ = directoryDispose()
					return adapterDispose()
				}, nil
			})
		},
	}
}

// defaultModelsForSchema renders the resolved model list as a stable shape
// the settings schema can declare (no nil entry surprises).
func defaultModelsForSchema(models []llm.ModelInfo) []any {
	if len(models) == 0 {
		return []any{}
	}
	out := make([]any, 0, len(models))
	for _, m := range models {
		entry := map[string]any{"id": m.ID}
		if m.Name != "" && m.Name != m.ID {
			entry["name"] = m.Name
		}
		if m.Description != "" {
			entry["description"] = m.Description
		}
		out = append(out, entry)
	}
	return out
}

// The built-in discovery list is advisory for explicitly configured IDs.
func (a *Adapter) AllowsConfiguredModel() bool { return a.config.Models == nil }
func (a *Adapter) CheckCredential() error      { _, err := a.credential(); return err }
func (a *Adapter) credential() (string, error) {
	key, ok := a.resolveKey(a.config.APIKeyEnv)
	if !ok || key == "" {
		return "", llm.NewLlmError(llm.CodeMissingCredential, fmt.Sprintf("llm-deepseek: credential %s is not configured", a.config.APIKeyEnv))
	}
	return key, nil
}

// Stream runs one streamed chat completion through the shared OpenAI-compatible
// core (dsh LlmAdapter.stream). The credential is resolved per call through the
// credentials seam; every successful stream ends with a terminal finish chunk.
func (a *Adapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	key, err := a.credential()
	if err != nil {
		return err
	}
	// 记录下来的 effort id 在出网前归一：旧版 catalog 宣传过 "off"，
	// 而端点只认 none|minimal|low|medium|high|xhigh|max，原样转发会让
	// 每一次请求都 400。
	opts.ReasoningEffort = normalizeReasoningEffort(opts.ReasoningEffort)
	return openaicompat.Stream(ctx, a.client, openaicompat.Request{
		BaseURL:                a.config.BaseURL,
		APIKey:                 key,
		Options:                opts,
		DefaultMaxTokens:       a.config.MaxTokens,
		DefaultReasoningEffort: normalizeReasoningEffort(a.config.ReasoningEffort),
		ErrPrefix:              "llm-deepseek",
	}, yield)
}

// deepseekSettingsSchema is the schemastery wire shape for the
// llm-deepseek section. Mirrors dsh llm-deepseek Config (apiKeyEnv,
// baseURL, thinking, reasoningEffort, maxTokens, models). The frontend's
// ProviderEditor layoutOf('llm-deepseek') reads every field; an absent
// type at the root would make schemastery rehydrate throw and the editor
// silently fall back to defaults.
//
// schemastery wire contract: every nested shape (inner / list / dict
// values) must be a uid pointing at a numbered ref, not an inline
// object. Inline objects get resolved to undefined by getRef during
// rehydration. Per-field validation that the wire shape cannot express
// (e.g. ladder ids) is enforced by validateDeepseekSettings at
// registration / write time.
func deepseekSettingsSchema() map[string]any {
	return map[string]any{
		"uid": 1,
		"refs": map[string]any{
			"1": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"apiKeyEnv":       2,
					"baseURL":         2,
					"thinking":        3,
					"reasoningEffort": 2,
					"maxTokens":       4,
					"models":          5,
				},
			},
			"2": map[string]any{"type": "string"},
			"3": map[string]any{
				"type": "union",
				"list": []any{6, 7},
			},
			"4": map[string]any{"type": "number", "min": 1, "step": 1},
			"5": map[string]any{
				"type":  "array",
				"inner": 8,
			},
			"6": map[string]any{"type": "const", "value": "enabled"},
			"7": map[string]any{"type": "const", "value": "disabled"},
			"8": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"id":          2,
					"name":        2,
					"description": 2,
				},
			},
		},
	}
}

// validateDeepseekSettings rejects structurally invalid sections at
// registration and write time. The schemastery wire shape checks types;
// this enforces the contract dsh's zod schema enforces — strings must be
// strings (not nil), maxTokens must be a positive integer (CLAUDE.md §4:
// encoding/json path uses float64, yaml.v3 path uses int).
func validateDeepseekSettings(value map[string]any) error {
	if value == nil {
		return nil // empty section falls back to registration defaults
	}
	for _, k := range []string{"apiKeyEnv", "baseURL", "thinking", "reasoningEffort"} {
		if v, ok := value[k]; ok {
			if _, ok := v.(string); !ok {
				return fmt.Errorf("llm-deepseek: %s must be a string", k)
			}
		}
	}
	if v, ok := value["maxTokens"]; ok {
		switch n := v.(type) {
		case nil:
			// optional
		case float64:
			if n <= 0 || n != float64(int64(n)) {
				return fmt.Errorf("llm-deepseek: maxTokens must be a positive integer")
			}
		case float32:
			if n <= 0 {
				return fmt.Errorf("llm-deepseek: maxTokens must be a positive integer")
			}
		case int, int32, int64:
			// any positive value is fine
		default:
			return fmt.Errorf("llm-deepseek: maxTokens must be a positive integer")
		}
	}
	if v, ok := value["thinking"]; ok {
		if s, _ := v.(string); s != "" && s != "enabled" && s != "disabled" {
			return fmt.Errorf("llm-deepseek: thinking must be \"enabled\" or \"disabled\"")
		}
	}
	if raw, ok := value["models"]; ok && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("llm-deepseek: models must be an array")
		}
		for i, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("llm-deepseek: models[%d] must be an object", i)
			}
			if id, _ := entry["id"].(string); id == "" {
				return fmt.Errorf("llm-deepseek: models[%d].id must be a non-empty string", i)
			}
		}
	}
	return nil
}

// ConnectionTarget reports the active route, never the resolved secret.
func (a *Adapter) ConnectionTarget() (string, string) { return a.config.BaseURL, a.config.APIKeyEnv }
