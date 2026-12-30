package llm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"gocordis/cordis"
)

// StreamEvent is the llm/stream waterfall (dsh: ctx.waterfall('llm/stream')).
// Listeners are synchronous middleware that may transform the call (options,
// yield wrapping, adapter replacement); the network streaming itself runs
// OUTSIDE the waterfall, because gocordis waterfalls must not block (§3.1 of
// docs/migration.md).
var StreamEvent = cordis.NewWaterfallEvent[*StreamCall, any]("llm/stream")

// AdaptersUpdated fires when the provider topology changed (dsh
// llm/adapters-updated, payload-free emit).
var AdaptersUpdated = cordis.NewEmitEvent[struct{}]("llm/adapters-updated")

// Adapter is one provider transport. Implementations stream chunks and must
// end every successful stream with a terminal finish chunk; a returned error
// is normalized by the runtime into a terminal error/aborted finish.
type Adapter interface {
	Stream(ctx context.Context, opts GenerateOptions, yield func(StreamChunk) error) error
}

// StreamCall is the llm/stream waterfall payload: listeners transform it
// before the runtime resolves the adapter (in the fallback) and streams
// (outside the waterfall).
type StreamCall struct {
	Options GenerateOptions
	Yield   func(StreamChunk) error
	// Adapter is resolved by the waterfall fallback (nil when no route
	// matches the provider).
	Adapter Adapter
}

// LlmRuntime is the ctx service "llm" (dsh LlmRuntime): an adapter registry
// plus the normalized streaming entry point.
type LlmRuntime struct {
	ctx    *cordis.Context
	mu     sync.RWMutex
	routes map[string]AdapterRegistration
	// directory is the configurable-provider catalog (dsh
	// LlmRuntime.directory). Keys are provider route ids; values carry the
	// display metadata and the user-settings address that the configuration
	// UI uses to address the per-provider profile.
	directory map[string]ConfigurableProvider
	// discoveries maps a provider settings namespace to its model listing
	// (dsh LlmRuntime.discoveries).
	discoveries map[string]DiscoverFunc
}

// AdapterRegistration is one live route (dsh AdapterRegistrationHandle).
type AdapterRegistration struct {
	Adapter  Adapter
	Disposer func() error
	// Info is the provider display metadata captured at registration
	// (dsh AdapterRegistration.provider).
	Info ProviderInfo
}

// ConfigurableProvider is one entry the configuration UI may address
// (dsh LlmConfigurableProvider). It is independent of the live route
// registry: a route may exist without a configuration entry (a
// "code-registered" provider), and a configuration entry may exist without
// a live route (a "dormant" provider waiting on settings to activate it).
type ConfigurableProvider struct {
	// Provider is the route id this entry activates when configured.
	Provider string
	// DisplayName is the human-readable provider name for selectors.
	DisplayName string
	// SettingsNs is the user-settings namespace whose section configures
	// this provider (dsh AGENT_DEFAULT_MODEL-style "namespace + path").
	SettingsNs string
	// SettingsPath is the path from that namespace's section root to this
	// provider's profile object; empty when the whole section is the
	// profile.
	SettingsPath []string
	// Declared distinguishes routes the adapter ships from routes a
	// runtime configuration added (true = configuration-only).
	Declared bool
}

// ConfigurableRegistration is the handle returned by
// RegisterConfigurableProviders. Its Disposer removes exactly the
// providers the registration installed (best-effort: if a later
// registration overwrote them, the original entries are dropped from the
// dispose list but a subsequent overwrite still wins).
type ConfigurableRegistration struct {
	rt    *LlmRuntime
	owned []string
}

// NewRuntime creates the runtime bound to ctx (provided under "llm").
func NewRuntime(ctx *cordis.Context) *LlmRuntime {
	return &LlmRuntime{
		ctx:       ctx,
		routes:    map[string]AdapterRegistration{},
		directory: map[string]ConfigurableProvider{},
	}
}

// RegisterAdapter registers one adapter for the given provider routes (dsh
// LlmRuntime.registerAdapter). The returned handle removes all the routes.
func (rt *LlmRuntime) RegisterAdapter(providers []string, adapter Adapter) (AdapterRegistration, error) {
	rt.mu.Lock()
	removed := false
	for _, p := range providers {
		rt.routes[p] = AdapterRegistration{Adapter: adapter, Info: providerInfoOf(adapter, p)}
	}
	rt.mu.Unlock()
	rt.emitUpdated()
	dispose := func() error {
		rt.mu.Lock()
		if !removed {
			removed = true
			for _, p := range providers {
				delete(rt.routes, p)
			}
		}
		rt.mu.Unlock()
		rt.emitUpdated()
		return nil
	}
	return AdapterRegistration{Adapter: adapter, Disposer: dispose}, nil
}

func (rt *LlmRuntime) emitUpdated() {
	cordis.Emit(rt.ctx, AdaptersUpdated, struct{}{})
}

// Resolve looks up the adapter registered for a provider route.
func (rt *LlmRuntime) Resolve(provider string) (Adapter, bool) {
	rt.mu.RLock()
	reg, ok := rt.routes[provider]
	rt.mu.RUnlock()
	return reg.Adapter, ok
}

// ListProviders returns display metadata for the registered provider routes
// (dsh LlmRuntime.listProviders), sorted by id for stable display.
func (rt *LlmRuntime) ListProviders() []ProviderInfo {
	rt.mu.RLock()
	out := make([]ProviderInfo, 0, len(rt.routes))
	for p, reg := range rt.routes {
		info := reg.Info
		if info.ID == "" {
			info = ProviderInfo{ID: p, Name: p}
		}
		out = append(out, info)
	}
	rt.mu.RUnlock()
	slices.SortFunc(out, func(a, b ProviderInfo) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// ProviderIDs returns just the registered route keys, sorted.
func (rt *LlmRuntime) ProviderIDs() []string {
	rt.mu.RLock()
	out := make([]string, 0, len(rt.routes))
	for p := range rt.routes {
		out = append(out, p)
	}
	rt.mu.RUnlock()
	slices.Sort(out)
	return out
}

// RegisterConfigurableProviders upserts the configuration directory with
// the given entries (dsh LlmRuntime.registerConfigurableProviders). The
// returned registration's Disposer removes exactly the providers this
// call installed.
//
// Validation is all-or-nothing: a single invalid entry, a duplicate
// provider within the call, or an empty settingsNs aborts the whole
// registration with INVALID_CATALOG and leaves the directory unchanged.
func (rt *LlmRuntime) RegisterConfigurableProviders(entries []ConfigurableProvider) (ConfigurableRegistration, error) {
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.Provider == "" || e.DisplayName == "" || e.SettingsNs == "" {
			return ConfigurableRegistration{}, NewLlmError(CodeInvalidCatalog,
				"llm: configurable providers need non-empty provider, displayName, and settingsNs")
		}
		if _, dup := seen[e.Provider]; dup {
			return ConfigurableRegistration{}, NewLlmError(CodeInvalidCatalog,
				"llm: duplicate configurable provider "+e.Provider)
		}
		seen[e.Provider] = struct{}{}
		for _, seg := range e.SettingsPath {
			if seg == "" {
				return ConfigurableRegistration{}, NewLlmError(CodeInvalidCatalog,
					"llm: configurable provider "+e.Provider+" has empty settingsPath segment")
			}
		}
	}
	owned := make([]string, 0, len(entries))
	rt.mu.Lock()
	for _, e := range entries {
		cp := ConfigurableProvider{
			Provider:     e.Provider,
			DisplayName:  e.DisplayName,
			SettingsNs:   e.SettingsNs,
			SettingsPath: append([]string(nil), e.SettingsPath...),
			Declared:     e.Declared,
		}
		rt.directory[e.Provider] = cp
		owned = append(owned, e.Provider)
	}
	rt.mu.Unlock()
	rt.emitUpdated()
	return ConfigurableRegistration{rt: rt, owned: owned}, nil
}

// ListConfigurableProviders returns the current configuration directory
// (dsh LlmRuntime.listConfigurableProviders), sorted by provider id for
// stable display. The returned slice is detached — mutating
// entry.SettingsPath does not affect the directory.
func (rt *LlmRuntime) ListConfigurableProviders() []ConfigurableProvider {
	rt.mu.RLock()
	out := make([]ConfigurableProvider, 0, len(rt.directory))
	for _, e := range rt.directory {
		out = append(out, ConfigurableProvider{
			Provider:     e.Provider,
			DisplayName:  e.DisplayName,
			SettingsNs:   e.SettingsNs,
			SettingsPath: append([]string(nil), e.SettingsPath...),
			Declared:     e.Declared,
		})
	}
	rt.mu.RUnlock()
	slices.SortFunc(out, func(a, b ConfigurableProvider) int {
		return strings.Compare(a.Provider, b.Provider)
	})
	return out
}

// Dispose removes the providers this registration installed. Safe to call
// repeatedly; idempotent. The caller is expected to dispose the prior
// registration before re-registering, so cross-plugin overlap is rare;
// when it happens, the latest registration wins and disposing the older
// one removes the entry.
func (reg ConfigurableRegistration) Dispose() error {
	if reg.rt == nil || reg.owned == nil {
		return nil
	}
	reg.rt.mu.Lock()
	for _, p := range reg.owned {
		delete(reg.rt.directory, p)
	}
	reg.rt.mu.Unlock()
	reg.rt.emitUpdated()
	return nil
}

// ListModels discovers models advertised by one registered provider
// (dsh LlmRuntime.listModels). Catalog membership is advisory and never
// changes routing or request validation. It rejects an adapter that returns
// invalid or duplicate model metadata with INVALID_CATALOG, and an unknown
// provider with NO_ADAPTER.
func (rt *LlmRuntime) ListModels(ctx context.Context, provider string) ([]ModelInfo, error) {
	adapter, ok := rt.Resolve(provider)
	if !ok {
		return nil, NewLlmError(CodeNoAdapter, "no adapter registered for provider "+provider)
	}
	ca, ok := adapter.(CatalogAdapter)
	if !ok {
		return []ModelInfo{}, nil
	}
	models, err := ca.ListModels(ctx, provider)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		if m.Provider != provider || m.ID == "" || m.Name == "" || seen[m.ID] {
			return nil, NewLlmError(CodeInvalidCatalog,
				"adapter returned invalid or duplicate model metadata for provider "+provider)
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	return out, nil
}

// CheckInteractiveModel checks the exact interactive route. Only adapters
// explicitly supporting free IDs can honor a configured default outside
// discovery. A catalog error is never evidence that a model is available.
func (rt *LlmRuntime) CheckInteractiveModel(ctx context.Context, provider, model string, configured bool) error {
	unavailable := errors.New("模型不可用：" + provider + "/" + model + "，请重新选择模型或检查提供方配置")
	if rt == nil || provider == "" || model == "" {
		return unavailable
	}
	adapter, ok := rt.Resolve(provider)
	if !ok {
		return errors.New("模型不可用，服务已移除或禁用，请重新选择模型")
	}
	models, err := rt.ListModels(ctx, provider)
	if err != nil {
		return errors.New("模型目录加载失败，请检查服务配置或切换模型")
	}
	if !slices.ContainsFunc(models, func(m ModelInfo) bool { return m.ID == model }) {
		free, ok := adapter.(interface{ AllowsConfiguredModel() bool })
		if !configured || !ok || !free.AllowsConfiguredModel() {
			return unavailable
		}
		if _, err := rt.ResolveModelInfo(ctx, provider, model); err != nil {
			return err
		}
	}
	if c, ok := adapter.(interface{ CheckCredential() error }); ok {
		return c.CheckCredential()
	}
	return nil
}

// ResolveModelInfo resolves and validates all metadata from the adapter that
// owns one exact route (dsh LlmRuntime.resolveModelInfo). Catalog membership
// remains advisory: an adapter that does not implement CatalogAdapter yields
// {provider, model, model}.
func (rt *LlmRuntime) ResolveModelInfo(ctx context.Context, provider, model string) (ResolvedModelInfo, error) {
	adapter, ok := rt.Resolve(provider)
	if !ok {
		return ResolvedModelInfo{}, NewLlmError(CodeNoAdapter, "no adapter registered for provider "+provider)
	}
	ca, ok := adapter.(CatalogAdapter)
	if !ok {
		return ResolvedModelInfo{ModelInfo: ModelInfo{Provider: provider, ID: model, Name: model}}, nil
	}
	resolved, err := ca.ResolveModel(ctx, provider, model)
	if err != nil {
		return ResolvedModelInfo{}, err
	}
	if resolved.Provider != provider || resolved.ID != model || resolved.Name == "" {
		return ResolvedModelInfo{}, NewLlmError(CodeInvalidCatalog,
			"adapter returned invalid exact model metadata for provider "+provider+" model "+model)
	}
	if resolved.Context != nil && resolved.Context.ContextWindow <= 0 {
		return ResolvedModelInfo{}, NewLlmError(CodeInvalidCatalog,
			"adapter returned invalid context metadata for provider "+provider+" model "+model)
	}
	return resolved, nil
}

// Stream dispatches one model call through the llm/stream waterfall and the
// resolved adapter (dsh LlmRuntime.stream). Adapter failures are normalized
// into a terminal error/aborted finish chunk and nil error — consumers read
// the finish reason, exactly like the TS stream contract.
func (rt *LlmRuntime) Stream(ctx *cordis.Context, opts GenerateOptions, yield func(StreamChunk) error) error {
	if yield == nil {
		return errors.New("llm: nil yield")
	}
	// Files never reach a provider natively (dsh request assembly):
	// project every file block to handle text for all adapters.
	opts.Messages = ProjectFilesToText(opts.Messages, opts.ResolveFilePath)
	// Request image budget (dsh route-local IMAGE_OFFLOAD_REQUIRED check):
	// retained occurrences over the route's base64 bound fail the call with
	// the count to offload; offloaded occurrences become placeholder text.
	if budget := rt.MaxRequestImageBytes(opts.Provider, opts.Model); budget > 0 {
		if n := RequiredImageOffload(opts.Messages, budget); n > 0 {
			_ = yield(StreamChunk{Type: ChunkFinish, Reason: FinishError, Failure: ImageOffloadFailure(n, budget)})
			return nil
		}
	}
	opts.Messages = ProjectOffloadedImages(opts.Messages, nil)
	call := &StreamCall{Options: opts, Yield: yield}
	_, err := cordis.Waterfall(ctx, StreamEvent, call, func() (any, error) {
		// Fallback: resolve the adapter route (fast map lookup, no blocking).
		a, ok := rt.Resolve(opts.Provider)
		if ok {
			call.Adapter = a
		}
		return nil, nil
	})
	if err != nil {
		return err
	}
	if call.Adapter == nil {
		_ = yield(StreamChunk{
			Type:    ChunkFinish,
			Reason:  FinishError,
			Failure: &LlmFailure{Code: CodeNoAdapter, Message: "no adapter registered for provider " + opts.Provider},
		})
		return nil
	}

	// The stream itself runs outside the waterfall (no scheduler lock held).
	signal := opts.Signal
	if signal == nil {
		signal = ctx.Std()
	}
	last := ""
	tracked := func(ch StreamChunk) error {
		if ch.Type == ChunkFinish {
			last = ch.Type
		}
		return yield(ch)
	}
	if aerr := call.Adapter.Stream(signal, call.Options, tracked); aerr != nil {
		if last == ChunkFinish {
			return nil // adapter already reported its own terminal finish
		}
		reason := FinishError
		if signal.Err() != nil {
			reason = FinishAborted
		}
		var failure *LlmFailure
		if le, ok := AsLlmError(aerr); ok {
			failure = &le.Failure
		} else {
			failure = &LlmFailure{Code: CodeNetwork, Message: aerr.Error()}
		}
		_ = yield(StreamChunk{Type: ChunkFinish, Reason: reason, Failure: failure})
	}
	return nil
}
