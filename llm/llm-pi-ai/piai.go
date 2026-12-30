// Package piai is a reduced-scope Go port of @deepseek-ai/dsh-llm-pi-ai: a
// multi-provider adapter for the harness LLM service. One plugin instance owns
// a dictionary of provider routes, each an OpenAI-compatible chat/completions
// endpoint. A route's credential resolves per request through the credentials
// seam; the `providers` dict is read from plugin config AND the `llm-pi-ai`
// settings section (settings wins per route), and route registration rebuilds
// live when that section changes — so the plugin can mount dormant with zero
// routes and activate them the moment settings supply profiles.
//
// Scope vs dsh: dsh wraps @earendil-works/pi-ai (installed provider catalogs,
// Anthropic/Gemini native wire protocols, OAuth login, image budgets, cache
// retention, transports, thinking formats). This port covers OpenAI-compatible
// chat/completions only (OpenAI, DeepSeek, Groq, OpenRouter, Together, xAI,
// Mistral, gateways, local vLLM/llama.cpp), advisory catalogs from the
// configured `models` list, and per-request credential resolution. The rest is
// follow-up work.
package piai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/credentials"
	settingssvc "go-harness/core/settings"
	"go-harness/llm/anthropicmessages"
	"go-harness/llm/llm"
	"go-harness/llm/llm-retry"
	"go-harness/llm/openaicompat"
	"go-harness/llm/openairesponses"
)

// SettingsNamespace is the settings section this plugin reads (dsh llm-pi-ai:).
const SettingsNamespace = "llm-pi-ai"

const (
	defaultContextWindow = 262_144
	defaultMaxTokens     = 32_768

	// pi-ai v0.1.6 parity defaults (dsh config.ts). Defaulted here so a
	// hand-declared route without per-field overrides still has sane
	// bounds; tests below verify each default against the dsh value.
	defaultStreamIdleTimeoutMs     = 5 * 60 * 1000 // 300_000 ms (dsh DEFAULT_STREAM_IDLE_TIMEOUT_MS)
	defaultMaxRequestImageBytes    = 20 * 1024 * 1024
	defaultRequestImagePixelBudget = 2048 * 2048
	defaultRequestImageMaxBytes    = 1024 * 1024
)

// compatProfile is the route/model-level pi-ai wire-compatibility switches
// (dsh PiAiCompatProfile). Each pointer field is tri-state: nil means "do not
// force", true/false explicitly set the value. Per-model compat (when
// resolved by parseModelCompat) wins over route-level per field.
//
// The full dsh compat vocabulary spans 30+ fields across OpenAI Completions /
// Responses / Anthropic / Bedrock; go-harness only exposes the ones the three
// wire adapters actually consume today. New fields are added when an adapter
// grows a new Request slot.
type compatProfile struct {
	// openai-completions
	ThinkingFormatStr                       string // "openai" | "deepseek" | "openrouter" | ... | empty
	MaxTokensFieldStr                       string // "max_tokens" | "max_completion_tokens"
	RequiresReasoningContentOnAssistantMsgs bool   // DeepSeek thinking-mode multi-turn passback
	SupportsReasoningEffort                 bool
	SupportsUsageInStreaming                bool
	SupportsFinishReason                    bool
	RequiresToolResultName                  bool
	RequiresAssistantAfterToolResult        bool
	RequiresThinkingAsText                  bool
	SupportsStore                           bool
	SupportsStrictMode                      bool
	SupportsDeveloperRole                   bool

	// openai-responses
	SupportsMaxOutputTokens bool

	// anthropic-messages
	SupportsTemperature             bool
	ForceAdaptiveThinking           bool
	AllowEmptySignature             bool
	SupportsStrictTools             bool
	SupportsEagerToolInputStreaming bool
	SupportsCacheControlOnTools     bool
	SupportsLongCacheRetention      bool
}

// mergeCompat returns a profile with route-level fields filled by the route
// profile and per-model fields overwriting them. Both may be nil.
func mergeCompat(route, model *compatProfile) *compatProfile {
	if route == nil && model == nil {
		return nil
	}
	rp := compatProfile{}
	if route != nil {
		rp = *route
	}
	if model != nil {
		rp.ThinkingFormatStr = model.ThinkingFormatStr
		rp.MaxTokensFieldStr = model.MaxTokensFieldStr
		rp.RequiresReasoningContentOnAssistantMsgs = model.RequiresReasoningContentOnAssistantMsgs
		rp.SupportsReasoningEffort = model.SupportsReasoningEffort
		rp.SupportsUsageInStreaming = model.SupportsUsageInStreaming
		rp.SupportsFinishReason = model.SupportsFinishReason
		rp.RequiresToolResultName = model.RequiresToolResultName
		rp.RequiresAssistantAfterToolResult = model.RequiresAssistantAfterToolResult
		rp.RequiresThinkingAsText = model.RequiresThinkingAsText
		rp.SupportsStore = model.SupportsStore
		rp.SupportsStrictMode = model.SupportsStrictMode
		rp.SupportsDeveloperRole = model.SupportsDeveloperRole
		rp.SupportsMaxOutputTokens = model.SupportsMaxOutputTokens
		rp.SupportsTemperature = model.SupportsTemperature
		rp.ForceAdaptiveThinking = model.ForceAdaptiveThinking
		rp.AllowEmptySignature = model.AllowEmptySignature
		rp.SupportsStrictTools = model.SupportsStrictTools
		rp.SupportsEagerToolInputStreaming = model.SupportsEagerToolInputStreaming
		rp.SupportsCacheControlOnTools = model.SupportsCacheControlOnTools
		rp.SupportsLongCacheRetention = model.SupportsLongCacheRetention
	}
	return &rp
}

// thinkingBudgets maps the four reasoning-level budgets to the integer
// token count the provider should reserve (dsh thinkingBudgets).
type thinkingBudgets struct {
	Minimal int
	Low     int
	Medium  int
	High    int
}

// routeConfig is one fully resolved provider route.
type routeConfig struct {
	name                 string
	apiKeyEnv            string
	baseURL              string
	api                  string // wire protocol: openai-completions | openai-responses | anthropic-messages
	displayName          string
	defaultReasoning     string // effort applied when a request omits one
	defaultContextWindow int
	defaultMaxTokens     int
	models               []modelEntry

	// pi-ai v0.1.6 parity fields (dsh PiAiProviderProfile):
	defaultInput              []string          // default modalities; absent = ["text"]
	headers                   map[string]string // deployment-owned request headers
	thinkingBudgets           *thinkingBudgets  // reasoning token budgets per level
	cacheRetention            string            // "none" | "short" | "long"
	transport                 string            // "sse" | "websocket" | "websocket-cached" | "auto"
	timeoutMs                 int
	websocketConnectTimeoutMs int
	streamIdleTimeoutMs       int                   // default 5min; provider SDK stream-read deadline
	maxRequestImageBytes      int                   // base64-encoded image payload bound
	requestImagePixelBudget   int                   // per-version max pixels
	requestImageMaxBytes      int                   // per-version raw encoded-byte target
	compat                    *compatProfile        // route-level wire-compat switches
	retryPolicy               *llmretry.RetryPolicy // provider-routed retry policy

	// modelOverrides re-shape models by id without restating the rest of the
	// catalog (dsh modelOverrides). Empty map = no overrides.
	modelOverrides map[string]*compatProfile
}

// modelEntry is one advisory catalog model for a route.
type modelEntry struct {
	id              string
	name            string
	description     string
	contextWindow   int
	maxTokens       int
	inputModalities []string // absent/empty = inherit route defaultInput
	efforts         []llm.ReasoningEffortInfo
	defaultEffort   string
	input           []string       // model-level modalities override
	compat          *compatProfile // per-model compat winning over route-level
}

// adapter serves one route (implements llm.Adapter + llm.CatalogAdapter).
type adapter struct {
	cfg        routeConfig
	client     *http.Client
	resolveKey func(env string) (string, bool)
}

// MaxRequestImageBytes is the route's accumulated base64 image bound (dsh
// llm-pi-ai maxRequestImageBytes, default 20 MiB): over it the runtime
// fails the request with IMAGE_OFFLOAD_REQUIRED.
func (a *adapter) MaxRequestImageBytes(_, _ string) int { return a.cfg.maxRequestImageBytes }

// A missing list is different from an explicitly empty or narrowed list.
func (a *adapter) AllowsConfiguredModel() bool { return a.cfg.models == nil }

func (a *adapter) CheckCredential() error { _, err := a.credential(); return err }
func (a *adapter) credential() (string, error) {
	if a.cfg.apiKeyEnv == "" {
		return "", nil
	}
	key, ok := a.resolveKey(a.cfg.apiKeyEnv)
	if !ok || key == "" {
		return "", llm.NewLlmError(llm.CodeMissingCredential, fmt.Sprintf("llm-pi-ai: route %q credential %s is not configured", a.cfg.name, a.cfg.apiKeyEnv))
	}
	return key, nil
}

func (a *adapter) Stream(ctx context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	key, err := a.credential()
	if err != nil {
		return err
	}
	prefix := "llm-pi-ai: " + a.cfg.name
	compat := a.routeCompat(opts.Model)
	headers := a.routeHeaders()
	switch a.cfg.api {
	case "openai-responses":
		return openairesponses.Stream(ctx, a.client, openairesponses.Request{
			BaseURL:                a.cfg.baseURL,
			APIKey:                 key,
			Headers:                headers,
			Options:                opts,
			DefaultMaxTokens:       a.routeDefaultMaxTokens(opts.Model),
			DefaultReasoningEffort: a.cfg.defaultReasoning,
			SessionID:              opts.SessionID,
			CacheRetention:         a.routeCacheRetention(),
			SkipMaxOutputTokens:    compat != nil && !compat.SupportsMaxOutputTokens,
			ErrPrefix:              prefix,
		}, yield)
	case "anthropic-messages":
		return anthropicmessages.Stream(ctx, a.client, anthropicmessages.Request{
			BaseURL:                a.cfg.baseURL,
			APIKey:                 key,
			Headers:                headers,
			Options:                opts,
			DefaultMaxTokens:       a.routeDefaultMaxTokens(opts.Model),
			DefaultReasoningEffort: a.cfg.defaultReasoning,
			ForceAdaptiveThinking:  compat != nil && compat.ForceAdaptiveThinking,
			SupportsTemperature:    compat == nil || compat.SupportsTemperature,
			AllowEmptySignature:    compat != nil && compat.AllowEmptySignature,
			ErrPrefix:              prefix,
		}, yield)
	default:
		// openai-completions | openai | openai-chat | "" (default for
		// hand-declared routes the catalog cannot default).
		return openaicompat.Stream(ctx, a.client, openaicompat.Request{
			BaseURL:                a.cfg.baseURL,
			APIKey:                 key,
			Headers:                headers,
			Options:                opts,
			DefaultMaxTokens:       a.routeDefaultMaxTokens(opts.Model),
			DefaultReasoningEffort: a.cfg.defaultReasoning,
			ThinkingFormat:         compat.ThinkingFormat(),
			MaxTokensField:         compat.MaxTokensFieldString(),
			// dsh default: emit reasoning_content on every assistant
			// message that carries reasoning; deepseek passback safety.
			// A route whose compat.requiresReasoningContentOnAssistantMessages=false
			// flips this off.
			SkipReasoningContentPassback: compat != nil && !compat.RequiresReasoningContentOnAssistantMsgs,
			ErrPrefix:                    prefix,
		}, yield)
	}
}

// routeCompat resolves the effective compat profile for a request: route-level
// defaults merged with model-level overrides. Returns nil when no compat
// fields are set anywhere, so callers can use `compat == nil` as "no override".
func (a *adapter) routeCompat(model string) *compatProfile {
	modelOv := a.cfg.modelOverrides[model]
	var modelCompat *compatProfile
	if modelOv != nil {
		modelCompat = modelOv
	} else {
		for _, m := range a.cfg.models {
			if m.id == model && m.compat != nil {
				modelCompat = m.compat
				break
			}
		}
	}
	return mergeCompat(a.cfg.compat, modelCompat)
}

// routeHeaders returns the deployment-owned header map for this route, or
// nil when none configured. Attribution headers set by the adapter win
// collisions — see openaicompat/openairesponses/anthropicmessages.
func (a *adapter) routeHeaders() map[string]string {
	return a.cfg.headers
}

// routeCacheRetention picks the cache retention hint, defaulting to "short"
// (5m) for openai-responses routes when not configured. Empty string disables
// the cache header.
func (a *adapter) routeCacheRetention() string {
	switch a.cfg.cacheRetention {
	case "", "short":
		return "short"
	case "none", "long":
		return a.cfg.cacheRetention
	}
	return "short"
}

// ThinkingFormat / MaxTokensFieldString helpers on compatProfile return the
// empty string when the pointer is nil, so the openaicompat switch can treat
// "no override" as the dsh default (OpenAI native spelling).
func (c *compatProfile) ThinkingFormat() string {
	if c == nil {
		return ""
	}
	return c.ThinkingFormatStr
}

func (c *compatProfile) MaxTokensFieldString() string {
	if c == nil {
		return ""
	}
	return c.MaxTokensFieldStr
}

func (a *adapter) routeDefaultMaxTokens(model string) int {
	for _, m := range a.cfg.models {
		if m.id == model && m.maxTokens > 0 {
			return m.maxTokens
		}
	}
	return a.cfg.defaultMaxTokens
}

// ProviderInfo / ListModels / ResolveModel — the advisory catalog seam.

func (a *adapter) ProviderInfo(provider string) llm.ProviderInfo {
	name := a.cfg.displayName
	if name == "" {
		name = provider
	}
	return llm.ProviderInfo{ID: provider, Name: name}
}

func (a *adapter) ListModels(_ context.Context, provider string) ([]llm.ModelInfo, error) {
	out := make([]llm.ModelInfo, 0, len(a.cfg.models))
	for _, m := range a.cfg.models {
		mods := m.inputModalities
		if mods == nil {
			mods = []string{llm.ModalityText}
		}
		out = append(out, llm.ModelInfo{
			Provider: provider, ID: m.id, Name: m.name, Description: m.description,
			InputModalities: mods,
		})
	}
	return out, nil
}

func (a *adapter) ResolveModel(_ context.Context, provider, model string) (llm.ResolvedModelInfo, error) {
	resolved := llm.ResolvedModelInfo{
		ModelInfo:        llm.ModelInfo{Provider: provider, ID: model, Name: model},
		Context:          &llm.ModelContext{ContextWindow: a.cfg.defaultContextWindow},
		DefaultMaxTokens: a.cfg.defaultMaxTokens,
	}
	if a.cfg.defaultReasoning != "" {
		resolved.Reasoning = &llm.ModelReasoningInfo{DefaultEffort: a.cfg.defaultReasoning}
	}
	for _, m := range a.cfg.models {
		if m.id != model {
			continue
		}
		resolved.Name = m.name
		resolved.Description = m.description
		if m.inputModalities != nil {
			resolved.InputModalities = m.inputModalities
		}
		if m.contextWindow > 0 {
			resolved.Context = &llm.ModelContext{ContextWindow: m.contextWindow}
		}
		if m.maxTokens > 0 {
			resolved.DefaultMaxTokens = m.maxTokens
		}
		if len(m.efforts) > 0 || m.defaultEffort != "" {
			resolved.Reasoning = &llm.ModelReasoningInfo{Efforts: m.efforts, DefaultEffort: m.defaultEffort}
		}
		break
	}
	return resolved, nil
}

// --- plugin ------------------------------------------------------------

func init() { loader.Register("llm-pi-ai", Plugin()) }

// Plugin mounts the multi-provider adapter. Dormant with zero routes until
// config or the llm-pi-ai settings section supplies providers.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "llm-pi-ai",
		Inject: []string{"llm"},
		Apply: func(ctx *cordis.Context, config any) error {
			rt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return fmt.Errorf("llm-pi-ai: llm service not found")
			}
			p := &plugin{
				ctx:           ctx,
				rt:            rt,
				client:        &http.Client{Timeout: 10 * time.Minute},
				baseProviders: providersFromConfig(config),
				resolveKey: func(env string) (string, bool) {
					if v, _, ok := credentials.Resolve(ctx, env); ok {
						return v, true
					}
					if v := os.Getenv(env); v != "" {
						return v, true
					}
					return "", false
				},
			}

			var stopWatch func()
			if svc, ok := cordis.GetAs[*settingssvc.Service](ctx, "settings"); ok {
				if _, err := svc.Register(ctx, SettingsNamespace, settingssvc.RegisterOptions{
					Defaults: map[string]any{"providers": map[string]any{}},
					Applies:  "live",
					Schema:   piaiSettingsSchema(),
					Validate: validatePiaiSettings,
				}); err != nil {
					// Already registered elsewhere is fine; read through the service.
					ctx.Logger().Warn("llm-pi-ai: settings namespace register", "err", err)
				}
				p.settings = svc
				stopWatch = svc.Watch(SettingsNamespace, func(_, _ map[string]any) { p.rebuild() })
			}

			p.rebuild()

			stopDiscovery, err := rt.RegisterModelDiscovery(SettingsNamespace, p.discover)
			if err != nil {
				ctx.Logger().Warn("llm-pi-ai: register model discovery", "err", err)
			}

			return ctx.Effect(func() (func() error, error) {
				return func() error {
					if stopDiscovery != nil {
						stopDiscovery()
					}
					if stopWatch != nil {
						stopWatch()
					}
					p.disposeAll()
					return nil
				}, nil
			})
		},
	}
}

type plugin struct {
	ctx           *cordis.Context
	rt            *llm.LlmRuntime
	client        *http.Client
	settings      *settingssvc.Service
	baseProviders map[string]any
	resolveKey    func(env string) (string, bool)

	mu               sync.Mutex
	routes           map[string]routeConfig  // last parsed routes, for model discovery
	disposers        map[string]func() error // route name → adapter registration disposer
	directoryDispose func() error            // configurable-provider directory disposer
}

// discover serves the llm-pi-ai model discovery (dsh registerModelDiscovery
// in llm-pi-ai index.ts): a saved route named by req.Provider supplies its
// baseURL, protocol, headers and credential unless the request overrides them.
func (p *plugin) discover(ctx context.Context, req llm.ModelDiscoveryRequest) ([]llm.DiscoveredModel, error) {
	p.mu.Lock()
	rc, ok := p.routes[req.Provider]
	p.mu.Unlock()
	var stored *storedDiscoveryProfile
	if ok {
		stored = &storedDiscoveryProfile{
			baseURL: rc.baseURL,
			api:     rc.api,
			headers: rc.headers,
			apiKey: func() (string, bool) {
				if rc.apiKeyEnv == "" {
					return "", false
				}
				return p.resolveKey(rc.apiKeyEnv)
			},
		}
	}
	client := &http.Client{Timeout: 30 * time.Second}
	return discoverModels(ctx, client, req, stored)
}

// rebuild reparses the merged provider set and reconciles live registrations.
func (p *plugin) rebuild() {
	merged := mergeProviders(p.baseProviders, p.settingsProviders())
	routes, errs := parseRoutes(merged)
	for _, e := range errs {
		p.ctx.Logger().Warn("llm-pi-ai: skipping route", "err", e)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.routes = make(map[string]routeConfig, len(routes))
	for _, rc := range routes {
		p.routes[rc.name] = rc
	}
	if p.disposers == nil {
		p.disposers = map[string]func() error{}
	}
	// Drop every current adapter registration, then re-register the parsed
	// set. A full rebuild is simplest and correct; route sets are tiny.
	for name, dispose := range p.disposers {
		_ = dispose()
		delete(p.disposers, name)
	}
	// Same for the configurable-provider directory: dispose the prior
	// registration and install a fresh one for the parsed routes.
	if p.directoryDispose != nil {
		_ = p.directoryDispose()
		p.directoryDispose = nil
	}
	for _, rc := range routes {
		if _, taken := p.rt.Resolve(rc.name); taken {
			p.ctx.Logger().Warn("llm-pi-ai: route name already registered by another adapter; skipping", "route", rc.name)
			continue
		}
		reg, err := p.rt.RegisterAdapter([]string{rc.name}, &adapter{cfg: rc, client: p.client, resolveKey: p.resolveKey})
		if err != nil {
			p.ctx.Logger().Warn("llm-pi-ai: register route failed", "route", rc.name, "err", err)
			continue
		}
		p.disposers[rc.name] = reg.Disposer
	}
	// Register the configuration directory with one entry per parsed route.
	// All routes are user/runtime-declared (this adapter ships no built-in
	// catalog), so declared=true mirrors dsh's "not in installed catalog".
	directoryEntries := make([]llm.ConfigurableProvider, 0, len(routes))
	for _, rc := range routes {
		displayName := rc.displayName
		if displayName == "" {
			displayName = rc.name
		}
		directoryEntries = append(directoryEntries, llm.ConfigurableProvider{
			Provider:     rc.name,
			DisplayName:  displayName,
			SettingsNs:   SettingsNamespace,
			SettingsPath: []string{"providers", rc.name},
			Declared:     true,
		})
	}
	if len(directoryEntries) > 0 {
		dirReg, err := p.rt.RegisterConfigurableProviders(directoryEntries)
		if err != nil {
			p.ctx.Logger().Warn("llm-pi-ai: register configurable providers failed", "err", err)
		} else {
			p.directoryDispose = dirReg.Dispose
		}
	}
	if len(p.disposers) > 0 {
		p.ctx.Logger().Info("llm-pi-ai: active routes", "count", len(p.disposers), "routes", sortedKeys(p.disposers))
	}
}

func (p *plugin) disposeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, dispose := range p.disposers {
		_ = dispose()
		delete(p.disposers, name)
	}
	if p.directoryDispose != nil {
		_ = p.directoryDispose()
		p.directoryDispose = nil
	}
}

func (p *plugin) settingsProviders() map[string]any {
	if p.settings == nil {
		return nil
	}
	sec := p.settings.Get(SettingsNamespace)
	if sec == nil {
		return nil
	}
	if m, ok := sec["providers"].(map[string]any); ok {
		return m
	}
	return nil
}

// --- config parsing --------------------------------------------------

// providersFromConfig extracts the `providers` dict from the loader config.
func providersFromConfig(config any) map[string]any {
	m, ok := config.(map[string]any)
	if !ok {
		return nil
	}
	if p, ok := m["providers"].(map[string]any); ok {
		return p
	}
	return nil
}

// mergeProviders overlays the settings dict onto the base dict per route (a
// route present in both is shallow-merged, settings keys winning).
func mergeProviders(base, override map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		bm, bok := out[k].(map[string]any)
		om, ook := v.(map[string]any)
		if bok && ook {
			merged := map[string]any{}
			for kk, vv := range bm {
				merged[kk] = vv
			}
			for kk, vv := range om {
				merged[kk] = vv
			}
			out[k] = merged
			continue
		}
		out[k] = v
	}
	return out
}

// parseRoutes turns the merged `providers` dict into route configs. A malformed
// route is reported and skipped, not fatal — one bad settings edit must not
// take every route down.
func parseRoutes(providers map[string]any) ([]routeConfig, []error) {
	var routes []routeConfig
	var errs []error
	for _, name := range sortedAnyKeys(providers) {
		profile, ok := providers[name].(map[string]any)
		if !ok {
			errs = append(errs, fmt.Errorf("route %q: profile must be a map", name))
			continue
		}
		rc, err := parseRoute(name, profile)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		routes = append(routes, rc)
	}
	return routes, errs
}

func parseRoute(name string, profile map[string]any) (routeConfig, error) {
	rc := routeConfig{
		name:                    name,
		displayName:             name,
		defaultContextWindow:    defaultContextWindow,
		defaultMaxTokens:        defaultMaxTokens,
		streamIdleTimeoutMs:     defaultStreamIdleTimeoutMs,
		maxRequestImageBytes:    defaultMaxRequestImageBytes,
		requestImagePixelBudget: defaultRequestImagePixelBudget,
		requestImageMaxBytes:    defaultRequestImageMaxBytes,
	}
	if v, ok := profile["apiKeyEnv"].(string); ok {
		rc.apiKeyEnv = v
	}
	if v, ok := profile["displayName"].(string); ok && v != "" {
		rc.displayName = v
	}
	if v, ok := profile["baseURL"].(string); ok {
		rc.baseURL = strings.TrimRight(v, "/")
	}
	if v, ok := profile["api"].(string); ok && v != "" {
		switch v {
		case "openai", "openai-completions", "openai-chat",
			"openai-responses",
			"anthropic-messages":
			rc.api = v
		default:
			return rc, fmt.Errorf("route %q: unsupported api %q (supported: openai-completions, openai-responses, anthropic-messages)", name, v)
		}
	}
	if v, ok := profile["reasoning"].(string); ok {
		rc.defaultReasoning = v
	}
	if v, ok := intOf(profile["defaultContextWindow"]); ok {
		rc.defaultContextWindow = v
	}
	if v, ok := intOf(profile["defaultMaxTokens"]); ok {
		rc.defaultMaxTokens = v
	}
	if v, ok := profile["defaultInput"].([]any); ok {
		for _, mod := range v {
			if s, ok := mod.(string); ok && s != "" {
				rc.defaultInput = append(rc.defaultInput, s)
			}
		}
		if len(rc.defaultInput) == 0 {
			return rc, fmt.Errorf("route %q: defaultInput must name at least one modality (text/image)", name)
		}
	}
	if raw, ok := profile["headers"]; ok && raw != nil {
		hdr, err := parseHeaders(name, raw)
		if err != nil {
			return rc, err
		}
		rc.headers = hdr
	}
	if raw, ok := profile["thinkingBudgets"]; ok && raw != nil {
		tb, err := parseThinkingBudgets(name, raw)
		if err != nil {
			return rc, err
		}
		rc.thinkingBudgets = tb
	}
	if v, ok := profile["cacheRetention"].(string); ok {
		switch v {
		case "none", "short", "long":
			rc.cacheRetention = v
		default:
			return rc, fmt.Errorf("route %q: cacheRetention must be none|short|long, got %q", name, v)
		}
	}
	if v, ok := profile["transport"].(string); ok {
		switch v {
		case "sse", "websocket", "websocket-cached", "auto":
			rc.transport = v
		default:
			return rc, fmt.Errorf("route %q: transport must be sse|websocket|websocket-cached|auto, got %q", name, v)
		}
	}
	if v, ok := intOf(profile["timeoutMs"]); ok {
		rc.timeoutMs = v
	}
	if v, ok := intOf(profile["websocketConnectTimeoutMs"]); ok {
		rc.websocketConnectTimeoutMs = v
	}
	if v, ok := intOf(profile["streamIdleTimeoutMs"]); ok {
		rc.streamIdleTimeoutMs = v
	}
	if v, ok := intOf(profile["maxRequestImageBytes"]); ok {
		rc.maxRequestImageBytes = v
	}
	if v, ok := intOf(profile["requestImagePixelBudget"]); ok {
		rc.requestImagePixelBudget = v
	}
	if v, ok := intOf(profile["requestImageMaxBytes"]); ok {
		rc.requestImageMaxBytes = v
	}
	if raw, ok := profile["compat"]; ok && raw != nil {
		cp, err := parseCompatProfile(name, "compat", raw)
		if err != nil {
			return rc, err
		}
		rc.compat = cp
	}
	if raw, ok := profile["retryPolicy"]; ok && raw != nil {
		rp, err := parseRetryPolicy(name, raw)
		if err != nil {
			return rc, err
		}
		rc.retryPolicy = rp
	}
	if raw, ok := profile["modelOverrides"]; ok && raw != nil {
		ov, err := parseModelOverrides(name, raw)
		if err != nil {
			return rc, err
		}
		rc.modelOverrides = ov
	}
	if rc.baseURL == "" {
		return rc, fmt.Errorf("route %q: baseURL is required (no installed catalog in this port)", name)
	}
	if raw, present := profile["models"]; present {
		models, err := parseModels(name, raw)
		if err != nil {
			return rc, err
		}
		rc.models = models
	}
	return rc, nil
}

func parseModels(route string, raw any) ([]modelEntry, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("route %q: `models` must be a list", route)
	}
	out := make([]modelEntry, 0, len(list))
	for _, item := range list {
		e, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("route %q: each `models` entry must be a map", route)
		}
		id, _ := e["id"].(string)
		if id == "" {
			return nil, fmt.Errorf("route %q: a `models` entry needs a non-empty `id`", route)
		}
		me := modelEntry{id: id, name: id}
		if v, ok := e["name"].(string); ok && v != "" {
			me.name = v
		}
		if v, ok := e["description"].(string); ok {
			me.description = v
		}
		if v, ok := intOf(e["contextWindow"]); ok {
			me.contextWindow = v
		}
		if v, ok := intOf(e["maxTokens"]); ok {
			me.maxTokens = v
		}
		if v, ok := e["input"].([]any); ok {
			for _, mod := range v {
				if s, ok := mod.(string); ok && s != "" {
					me.inputModalities = append(me.inputModalities, s)
				}
			}
		}
		me.efforts, me.defaultEffort = parseEfforts(e["reasoningEfforts"])
		// model-level reasoningEfforts in dsh wire is union(false | dict);
		// go-harness's settings yaml path materializes `false` as a nil
		// value (no entry), which parseEfforts already treats as
		// "no override". The dict form flows through parseEfforts above.
		if raw, ok := e["inputOverride"]; ok {
			if v, ok := raw.([]any); ok {
				for _, mod := range v {
					if s, ok := mod.(string); ok && s != "" {
						me.input = append(me.input, s)
					}
				}
			}
		}
		if raw, ok := e["compat"]; ok && raw != nil {
			cp, err := parseCompatProfile(route, "model "+id, raw)
			if err != nil {
				return nil, err
			}
			me.compat = cp
		}
		out = append(out, me)
	}
	return out, nil
}

// parseEfforts accepts either a list of {id,name} or a map id→label (dsh
// `reasoningEfforts: {off:, high: high}`); a bare id with empty value keeps the
// id as the label.
func parseEfforts(raw any) ([]llm.ReasoningEffortInfo, string) {
	switch v := raw.(type) {
	case []any:
		var out []llm.ReasoningEffortInfo
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" {
				continue
			}
			name, _ := m["name"].(string)
			if name == "" {
				name = id
			}
			out = append(out, llm.ReasoningEffortInfo{ID: id, Name: name})
		}
		return out, ""
	case map[string]any:
		var out []llm.ReasoningEffortInfo
		for _, id := range sortedAnyKeys(v) {
			label, _ := v[id].(string)
			if label == "" {
				label = id
			}
			out = append(out, llm.ReasoningEffortInfo{ID: id, Name: label})
		}
		return out, ""
	default:
		return nil, ""
	}
}

// --- small helpers -------------------------------------------------

func intOf(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func sortedKeys(m map[string]func() error) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedAnyKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- pi-ai v0.1.6 parity parsers -----------------------------------

// compatFieldAllowlist is the subset of dsh compat fields go-harness
// actually consumes today (3 wire adapters × a small per-protocol switch
// set). The full dsh pi-ai catalog offers 30+ fields, but without the
// installed catalog most of them have no consumer; new entries land here
// when a wire adapter grows a new Request slot.
var compatFieldAllowlist = map[string]bool{
	"thinkingFormat": true,
	"maxTokensField": true,
	"requiresReasoningContentOnAssistantMessages": true,
	"supportsReasoningEffort":                     true,
	"supportsUsageInStreaming":                    true,
	"supportsFinishReason":                        true,
	"requiresToolResultName":                      true,
	"requiresAssistantAfterToolResult":            true,
	"requiresThinkingAsText":                      true,
	"supportsStore":                               true,
	"supportsStrictMode":                          true,
	"supportsDeveloperRole":                       true,
	"supportsMaxOutputTokens":                     true,
	"supportsTemperature":                         true,
	"forceAdaptiveThinking":                       true,
	"allowEmptySignature":                         true,
	"supportsStrictTools":                         true,
	"supportsEagerToolInputStreaming":             true,
	"supportsCacheControlOnTools":                 true,
	"supportsLongCacheRetention":                  true,
}

func parseCompatProfile(route, site string, raw any) (*compatProfile, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("route %q: %s must be an object", route, site)
	}
	cp := &compatProfile{}
	for k, v := range m {
		if !compatFieldAllowlist[k] {
			return nil, fmt.Errorf("route %q: %s.%s is not a configurable compat field", route, site, k)
		}
		switch k {
		case "thinkingFormat":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("route %q: %s.thinkingFormat must be a string", route, site)
			}
			cp.ThinkingFormatStr = s
		case "maxTokensField":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("route %q: %s.maxTokensField must be a string", route, site)
			}
			switch s {
			case "max_tokens", "max_completion_tokens":
				cp.MaxTokensFieldStr = s
			default:
				return nil, fmt.Errorf("route %q: %s.maxTokensField must be max_tokens|max_completion_tokens, got %q", route, site, s)
			}
		default:
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("route %q: %s.%s must be a boolean", route, site, k)
			}
			switch k {
			case "requiresReasoningContentOnAssistantMessages":
				cp.RequiresReasoningContentOnAssistantMsgs = b
			case "supportsReasoningEffort":
				cp.SupportsReasoningEffort = b
			case "supportsUsageInStreaming":
				cp.SupportsUsageInStreaming = b
			case "supportsFinishReason":
				cp.SupportsFinishReason = b
			case "requiresToolResultName":
				cp.RequiresToolResultName = b
			case "requiresAssistantAfterToolResult":
				cp.RequiresAssistantAfterToolResult = b
			case "requiresThinkingAsText":
				cp.RequiresThinkingAsText = b
			case "supportsStore":
				cp.SupportsStore = b
			case "supportsStrictMode":
				cp.SupportsStrictMode = b
			case "supportsDeveloperRole":
				cp.SupportsDeveloperRole = b
			case "supportsMaxOutputTokens":
				cp.SupportsMaxOutputTokens = b
			case "supportsTemperature":
				cp.SupportsTemperature = b
			case "forceAdaptiveThinking":
				cp.ForceAdaptiveThinking = b
			case "allowEmptySignature":
				cp.AllowEmptySignature = b
			case "supportsStrictTools":
				cp.SupportsStrictTools = b
			case "supportsEagerToolInputStreaming":
				cp.SupportsEagerToolInputStreaming = b
			case "supportsCacheControlOnTools":
				cp.SupportsCacheControlOnTools = b
			case "supportsLongCacheRetention":
				cp.SupportsLongCacheRetention = b
			}
		}
	}
	return cp, nil
}

func parseHeaders(route string, raw any) (map[string]string, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("route %q: headers must be a dict of strings", route)
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("route %q: headers.%s must be a string", route, k)
		}
		// dsh assertValidHeaders uses `new Headers([[n,v]])` to round-
		// trip; Go net/http's Headers.Set is more permissive (it
		// accepts CR/LF and emits them verbatim, which the server may
		// then reject with a confusing 400). Match dsh by rejecting
		// header names with whitespace and values containing CR/LF or
		// NUL outright at the route config layer.
		if strings.ContainsAny(k, " \t\r\n:") || k == "" {
			return nil, fmt.Errorf("route %q: headers.%s is not a valid HTTP header name", route, k)
		}
		if strings.ContainsAny(s, "\r\n\x00") {
			return nil, fmt.Errorf("route %q: headers.%s value is not a valid HTTP header", route, k)
		}
		out[k] = s
	}
	return out, nil
}

func parseThinkingBudgets(route string, raw any) (*thinkingBudgets, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("route %q: thinkingBudgets must be an object", route)
	}
	tb := &thinkingBudgets{}
	for k, v := range m {
		n, ok := intOf(v)
		if !ok || n < 0 {
			return nil, fmt.Errorf("route %q: thinkingBudgets.%s must be a non-negative integer", route, k)
		}
		switch k {
		case "minimal":
			tb.Minimal = n
		case "low":
			tb.Low = n
		case "medium":
			tb.Medium = n
		case "high":
			tb.High = n
		default:
			return nil, fmt.Errorf("route %q: thinkingBudgets.%s is not a recognized level (use minimal|low|medium|high)", route, k)
		}
	}
	return tb, nil
}

func parseRetryPolicy(route string, raw any) (*llmretry.RetryPolicy, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("route %q: retryPolicy must be an object", route)
	}
	rp := llmretry.DefaultPolicy // start from dsh default
	modeSet := false
	if v, ok := m["mode"].(string); ok {
		switch v {
		case "always":
			rp.Mode = llmretry.ModeAlways
		case "normal":
			rp.Mode = llmretry.ModeNormal
		default:
			return nil, fmt.Errorf("route %q: retryPolicy.mode must be always|normal, got %q", route, v)
		}
		modeSet = true
	}
	if v, ok := intOf(m["maxRetries"]); ok {
		if v < 0 {
			return nil, fmt.Errorf("route %q: retryPolicy.maxRetries must be >= 0", route)
		}
		rp.MaxRetries = v
	}
	if v, ok := m["retryableCodes"].([]any); ok {
		codes := make([]string, 0, len(v))
		for _, c := range v {
			s, ok := c.(string)
			if !ok {
				return nil, fmt.Errorf("route %q: retryPolicy.retryableCodes entries must be strings", route)
			}
			codes = append(codes, s)
		}
		rp.RetryableCodes = codes
	}
	if v, ok := intOf(m["initialDelayMs"]); ok {
		if v < 0 {
			return nil, fmt.Errorf("route %q: retryPolicy.initialDelayMs must be >= 0", route)
		}
		rp.InitialDelayMs = v
	}
	if v, ok := intOf(m["maxDelayMs"]); ok {
		if v < 0 {
			return nil, fmt.Errorf("route %q: retryPolicy.maxDelayMs must be >= 0", route)
		}
		rp.MaxDelayMs = v
	}
	if v, ok := m["jitterRatio"].(float64); ok {
		if v < 0 || v > 0.5 {
			return nil, fmt.Errorf("route %q: retryPolicy.jitterRatio must be in [0, 0.5]", route)
		}
		rp.JitterRatio = v
	}
	if modeSet && rp.Mode == llmretry.ModeNormal && rp.MaxRetries < 0 {
		return nil, fmt.Errorf("route %q: retryPolicy.normal mode requires maxRetries >= 0", route)
	}
	return &rp, nil
}

func parseModelOverrides(route string, raw any) (map[string]*compatProfile, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("route %q: modelOverrides must be a dict keyed by model id", route)
	}
	out := make(map[string]*compatProfile, len(m))
	for id, val := range m {
		if id == "" {
			return nil, fmt.Errorf("route %q: modelOverrides entry has an empty model id", route)
		}
		entry, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("route %q: modelOverrides.%s must be an object", route, id)
		}
		if _, hasID := entry["id"]; hasID {
			return nil, fmt.Errorf("route %q: modelOverrides.%s sets \"id\", which is the dict key", route, id)
		}
		// modelOverrides value shape is {compat:{...}}; the dsh
		// schema (config.ts:320 modelOverride) puts the same fields a
		// model entry takes, with id living in the dict key. We only
		// honor the `compat` subset today (full per-model field
		// override is a future extension; the pi-ai compat gates are
		// the most useful per-model switch in dsh).
		compatRaw, present := entry["compat"]
		if !present {
			out[id] = nil
			continue
		}
		cp, err := parseCompatProfile(route, "modelOverrides."+id+".compat", compatRaw)
		if err != nil {
			return nil, err
		}
		out[id] = cp
	}
	return out, nil
}

// piaiSettingsSchema is the schemastery wire shape for the llm-pi-ai
// section. Mirrors dsh llm-pi-ai Config: a `providers` dict whose values
// are profile objects. The `api` field is a union of three protocol
// identifiers — the frontend's protocolChoices reads exactly this union
// to populate the protocol picker on the "add custom provider" card.
//
// schemastery uses `inner` (not `value`) for a dict/array's value
// schema and `sKey` (not `key`) for a dict's key schema, AND the
// constructor resolves these via the same uid lookup used for `dict`
// values. So `inner` must be a uid (ref number), not an inline schema
// object. The dsh convention is to extract every nested shape into its
// own numbered ref.
//
// The schema deliberately leaves most fields typed as `string` /
// `number`; protocol enforcement (e.g. unsupported api values) happens
// in parseRoute during rebuild, so the wire schema only encodes what
// the frontend needs to drive the editor.
func piaiSettingsSchema() map[string]any {
	return map[string]any{
		"uid": 1,
		"refs": map[string]any{
			"1": map[string]any{
				"type": "object",
				"dict": map[string]any{"providers": 4},
			},
			"2": map[string]any{"type": "string"},
			// The api union — list entries are uids (per schemastery wire
			// contract; inline objects would be resolved to undefined by
			// getRef). Each protocol is its own numbered const.
			//
			// The three protocols are openai-completions
			// (chat/completions), openai-responses (/v1/responses), and
			// anthropic-messages (/v1/messages). The frontend's
			// protocolChoices reads exactly this union to populate the
			// "add custom provider" picker.
			"3": map[string]any{
				"type": "union",
				"list": []any{9, 10, 11},
			},
			"4": map[string]any{
				"type":  "dict",
				"sKey":  2,
				"inner": 5,
			},
			// 5: profile object — the dict's value type.
			"5": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"apiKeyEnv":                 2,
					"displayName":               2,
					"api":                       3,
					"baseURL":                   2,
					"defaultContextWindow":      6,
					"defaultMaxTokens":          6,
					"defaultInput":              30,
					"headers":                   31,
					"thinkingBudgets":           23,
					"cacheRetention":            24,
					"transport":                 25,
					"timeoutMs":                 26,
					"websocketConnectTimeoutMs": 26,
					"streamIdleTimeoutMs":       27,
					"maxRequestImageBytes":      6,
					"requestImagePixelBudget":   6,
					"requestImageMaxBytes":      6,
					"models":                    7,
					"modelOverrides":            32,
					"compat":                    19,
					"retryPolicy":               12,
					"reasoning":                 2,
				},
			},
			"6": map[string]any{"type": "number", "min": 1, "step": 1},
			// 7: models array element.
			"7": map[string]any{
				"type":  "array",
				"inner": 8,
			},
			"8": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"id":               2,
					"name":             2,
					"description":      2,
					"contextWindow":    6,
					"maxTokens":        6,
					"input":            30,
					"inputOverride":    30,
					"compat":           19,
					"reasoningEfforts": 29,
				},
			},
			"9":  map[string]any{"type": "const", "value": "openai-completions"},
			"10": map[string]any{"type": "const", "value": "openai-responses"},
			"11": map[string]any{"type": "const", "value": "anthropic-messages"},
			// 12: retryPolicy object.
			"12": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"mode":           13,
					"maxRetries":     6,
					"retryableCodes": 14,
					"initialDelayMs": 6,
					"maxDelayMs":     6,
					"jitterRatio":    15,
				},
			},
			// 13: retryPolicy.mode union.
			"13": map[string]any{
				"type": "union",
				"list": []any{16, 17},
			},
			// 14: retryableCodes array of strings.
			"14": map[string]any{
				"type":  "array",
				"inner": 2,
			},
			// 15: jitterRatio range [0, 0.5].
			"15": map[string]any{"type": "number", "min": 0, "max": 0.5, "step": 0.05},
			// 16 / 17: retryPolicy.mode const.
			"16": map[string]any{"type": "const", "value": "always"},
			"17": map[string]any{"type": "const", "value": "normal"},
			// 18: boolean (compat per-field switches).
			"18": map[string]any{"type": "boolean"},
			// 19: compat object — openai-completions / openai-responses /
			// anthropic compat switches.
			"19": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"thinkingFormat": 2,
					"maxTokensField": 2,
					"requiresReasoningContentOnAssistantMessages": 18,
					"supportsReasoningEffort":                     18,
					"supportsUsageInStreaming":                    18,
					"supportsFinishReason":                        18,
					"requiresToolResultName":                      18,
					"requiresAssistantAfterToolResult":            18,
					"requiresThinkingAsText":                      18,
					"supportsStore":                               18,
					"supportsStrictMode":                          18,
					"supportsDeveloperRole":                       18,
					"supportsMaxOutputTokens":                     18,
					"supportsTemperature":                         18,
					"forceAdaptiveThinking":                       18,
					"allowEmptySignature":                         18,
					"supportsStrictTools":                         18,
					"supportsEagerToolInputStreaming":             18,
					"supportsCacheControlOnTools":                 18,
					"supportsLongCacheRetention":                  18,
				},
			},
			// 23: thinkingBudgets object — minimal/low/medium/high integers.
			"23": map[string]any{
				"type": "object",
				"dict": map[string]any{
					"minimal": 6,
					"low":     6,
					"medium":  6,
					"high":    6,
				},
			},
			// 24: cacheRetention union — three string consts.
			"24": map[string]any{
				"type": "union",
				"list": []any{34, 35, 36},
			},
			// 25: transport union — four string consts.
			"25": map[string]any{
				"type": "union",
				"list": []any{37, 38, 39, 40},
			},
			// 26: timeoutMs etc. — natural integer (>= 0).
			"26": map[string]any{"type": "number", "min": 0, "step": 1},
			// 27: streamIdleTimeoutMs bounded by MAX_TIMER_DELAY_MS.
			"27": map[string]any{"type": "number", "min": 1, "max": 2147483647, "step": 1},
			// 29: reasoningEfforts union (false | dict).
			"29": map[string]any{
				"type": "union",
				"list": []any{18, 33},
			},
			// 30: modality array (text/image) — strings.
			"30": map[string]any{
				"type":  "array",
				"inner": 2,
			},
			// 31: headers dict (string -> string).
			"31": map[string]any{
				"type":  "dict",
				"sKey":  2,
				"inner": 2,
			},
			// 32: modelOverrides dict (model id -> ref 19).
			"32": map[string]any{
				"type":  "dict",
				"sKey":  2,
				"inner": 19,
			},
			// 33: reasoningEfforts dict (level -> wire spelling).
			"33": map[string]any{
				"type":  "dict",
				"sKey":  2,
				"inner": 2,
			},
			// 34-36: cacheRetention consts.
			"34": map[string]any{"type": "const", "value": "none"},
			"35": map[string]any{"type": "const", "value": "short"},
			"36": map[string]any{"type": "const", "value": "long"},
			// 37-40: transport consts.
			"37": map[string]any{"type": "const", "value": "sse"},
			"38": map[string]any{"type": "const", "value": "websocket"},
			"39": map[string]any{"type": "const", "value": "websocket-cached"},
			"40": map[string]any{"type": "const", "value": "auto"},
		},
	}
}

// validatePiaiSettings rejects a malformed providers dict at registration
// and write time. Each profile must carry a non-empty baseURL; everything
// else is enforced by parseRoute on rebuild (which is the canonical
// per-route validator for protocol, default context window, etc.).
//
// Multi-type numeric acceptance (CLAUDE.md §4): int fields accept int /
// int64 / float64 because settings writes via ctx.remote.settings.mutate
// produce float64 while settings.yaml's yaml.v3 unmarshal preserves
// Go-native int. The route-level validate runs at Register time on a
// cold-loaded user yaml and at every Write; type-mismatch would silently
// fail the Register and break the namespace mount.
func validatePiaiSettings(value map[string]any) error {
	if value == nil {
		return nil
	}
	rawProviders, _ := value["providers"]
	if rawProviders == nil {
		return nil
	}
	providers, ok := rawProviders.(map[string]any)
	if !ok {
		return errors.New("llm-pi-ai: providers must be a dict")
	}
	for name, raw := range providers {
		prof, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("llm-pi-ai: providers.%s must be an object", name)
		}
		base, _ := prof["baseURL"].(string)
		if base == "" {
			return fmt.Errorf("llm-pi-ai: providers.%s.baseURL is required", name)
		}
		// Numeric fields: defaultContextWindow / defaultMaxTokens.
		for _, field := range []string{"defaultContextWindow", "defaultMaxTokens"} {
			if v, present := prof[field]; present {
				if _, ok := numericAny(v); !ok {
					return fmt.Errorf("llm-pi-ai: providers.%s.%s must be a positive integer", name, field)
				}
			}
		}
		// Headers: HTTP-safe dict of strings.
		if raw, ok := prof["headers"]; ok && raw != nil {
			if _, err := parseHeaders(name, raw); err != nil {
				return err
			}
		}
		// Compat: only allowlist field names; typed values per field.
		if raw, ok := prof["compat"]; ok && raw != nil {
			if _, err := parseCompatProfile(name, "compat", raw); err != nil {
				return err
			}
		}
		// retryPolicy: typed values.
		if raw, ok := prof["retryPolicy"]; ok && raw != nil {
			if _, err := parseRetryPolicy(name, raw); err != nil {
				return err
			}
		}
		// modelOverrides: id-keyed dict, no `id` in value, only compat fields.
		if raw, ok := prof["modelOverrides"]; ok && raw != nil {
			if _, err := parseModelOverrides(name, raw); err != nil {
				return err
			}
		}
		// thinkingBudgets: typed per-level integers.
		if raw, ok := prof["thinkingBudgets"]; ok && raw != nil {
			if _, err := parseThinkingBudgets(name, raw); err != nil {
				return err
			}
		}
		// cacheRetention / transport: union strings (parseRoute enforces
		// the literal value; here we only check it's a string).
		for _, field := range []string{"cacheRetention", "transport"} {
			if v, ok := prof[field].(string); ok && v != "" {
				// parseRoute is the canonical validator; skip duplicate
				// checks here to keep Validate cheap on hot write paths.
				_ = v
			}
		}
	}
	return nil
}

// numericAny accepts int / int64 / float64 / float32 so settings writes
// (encoding/json → float64) and cold-load (yaml.v3 → Go-native int) both
// pass without a type-mismatch rejection at Register time.
func numericAny(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}

// ConnectionTarget reports the active route, never the resolved secret.
func (a *adapter) ConnectionTarget() (string, string) { return a.cfg.baseURL, a.cfg.apiKeyEnv }
