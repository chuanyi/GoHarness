package web

import (
	"context"
	"fmt"
	"os"
	"sync"
)

// EnvSearchProvider is the operational override for the search selector
// (dsh $DSH_WEB_SEARCH_PROVIDER). Equal precedence to the configured id;
// NOT a hidden priority chain — the env value is checked at construction
// and either wins or is ignored; the seam then resolves at call time.
const EnvSearchProvider = "DSH_WEB_SEARCH_PROVIDER"

// EnvFetchProvider is the operational override for the fetch selector
// (dsh $DSH_WEB_FETCH_PROVIDER).
const EnvFetchProvider = "DSH_WEB_FETCH_PROVIDER"

// EnvDownloadProvider is the operational override for the download
// selector. Mirrors EnvFetchProvider; empty = auto-select at call time.
const EnvDownloadProvider = "DSH_WEB_DOWNLOAD_PROVIDER"

// RuntimeConfig is the seam's static configuration (dsh WebRuntimeConfig).
// SearchProvider / FetchProvider / DownloadProvider pin which registered
// provider wins; all are optional and fall through to env overrides
// then to single-usable auto-selection at call time.
type RuntimeConfig struct {
	// SearchProvider is the explicit search provider id (empty = auto).
	SearchProvider string
	// FetchProvider is the explicit fetch provider id (empty = auto).
	FetchProvider string
	// DownloadProvider is the explicit download provider id (empty = auto).
	DownloadProvider string
}

// resolveConfig folds config + env overrides (env wins when set, per dsh
// semantics: "operational overrides feed the SAME fields").
func resolveConfig(cfg RuntimeConfig) (RuntimeConfig, error) {
	if v := os.Getenv(EnvSearchProvider); v != "" {
		cfg.SearchProvider = v
	}
	if v := os.Getenv(EnvFetchProvider); v != "" {
		cfg.FetchProvider = v
	}
	if v := os.Getenv(EnvDownloadProvider); v != "" {
		cfg.DownloadProvider = v
	}
	return cfg, nil
}

// WebRuntime is the ctx service "web" (dsh WebRuntime). It owns the
// provider registries, the configured ids, and the selection logic.
//
// Concurrency: the registry maps are guarded by RWMutex so concurrent
// Search/Fetch calls from different agent sessions do not race with
// Register/Dispose. Reads (Search/Fetch) take the read lock; writes
// (Register) take the write lock.
type WebRuntime struct {
	// searchProviderId is resolved once at construction (config + env);
	// empty means "auto-select at call time".
	searchProviderId string
	// fetchProviderId mirrors searchProviderId.
	fetchProviderId string
	// downloadProviderId mirrors fetchProviderId. Empty until a
	// download provider is registered.
	downloadProviderId string

	mu                sync.RWMutex
	searchProviders   map[string]WebSearchProvider
	fetchProviders    map[string]WebFetchProvider
	downloadProviders map[string]WebDownloadProvider
}

// NewWebRuntime builds the seam with the resolved configuration.
func NewWebRuntime(cfg RuntimeConfig) (*WebRuntime, error) {
	resolved, err := resolveConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("web: resolve config: %w", err)
	}
	return &WebRuntime{
		searchProviderId:   resolved.SearchProvider,
		fetchProviderId:    resolved.FetchProvider,
		downloadProviderId: resolved.DownloadProvider,
		searchProviders:    map[string]WebSearchProvider{},
		fetchProviders:     map[string]WebFetchProvider{},
		downloadProviders:  map[string]WebDownloadProvider{},
	}, nil
}

// RegisterSearchProvider adds p to the search registry. Throws
// WEB_DUPLICATE_PROVIDER when an entry with the same id already exists.
// Returns a synchronous disposer (fiber-scoped via ctx.Effect in callers).
func (r *WebRuntime) RegisterSearchProvider(p WebSearchProvider) func() {
	if p == nil {
		panic("web: RegisterSearchProvider: nil provider")
	}
	id := p.ID()
	if id == "" {
		panic("web: RegisterSearchProvider: empty id")
	}
	r.mu.Lock()
	if _, dup := r.searchProviders[id]; dup {
		r.mu.Unlock()
		// The dsh surface throws on duplicate so a misconfigured bundle
		// fails loud at boot; we mirror by panicking — the caller is a
		// cordis Apply, where panic propagates as Failed state.
		panic(NewWebError(CodeDuplicateProvider,
			fmt.Sprintf("a web search provider with id %q is already registered", id), nil))
	}
	r.searchProviders[id] = p
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.searchProviders, id)
		r.mu.Unlock()
	}
}

// RegisterFetchProvider mirrors RegisterSearchProvider for fetch.
func (r *WebRuntime) RegisterFetchProvider(p WebFetchProvider) func() {
	if p == nil {
		panic("web: RegisterFetchProvider: nil provider")
	}
	id := p.ID()
	if id == "" {
		panic("web: RegisterFetchProvider: empty id")
	}
	r.mu.Lock()
	if _, dup := r.fetchProviders[id]; dup {
		r.mu.Unlock()
		panic(NewWebError(CodeDuplicateProvider,
			fmt.Sprintf("a web fetch provider with id %q is already registered", id), nil))
	}
	r.fetchProviders[id] = p
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.fetchProviders, id)
		r.mu.Unlock()
	}
}

// RegisterDownloadProvider mirrors RegisterFetchProvider for download.
func (r *WebRuntime) RegisterDownloadProvider(p WebDownloadProvider) func() {
	if p == nil {
		panic("web: RegisterDownloadProvider: nil provider")
	}
	id := p.ID()
	if id == "" {
		panic("web: RegisterDownloadProvider: empty id")
	}
	r.mu.Lock()
	if _, dup := r.downloadProviders[id]; dup {
		r.mu.Unlock()
		panic(NewWebError(CodeDuplicateProvider,
			fmt.Sprintf("a web download provider with id %q is already registered", id), nil))
	}
	r.downloadProviders[id] = p
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.downloadProviders, id)
		r.mu.Unlock()
	}
}

// SetSearchProvider updates the configured search provider id at
// runtime. Empty string is the sentinel for "auto-select at call time"
// (matches the dsh semantics — an unset field is not a configured
// pin). Subsequent Search() calls resolve against the new id; no
// re-register of the providers is needed because the registry maps
// stay untouched.
func (r *WebRuntime) SetSearchProvider(id string) {
	r.mu.Lock()
	r.searchProviderId = id
	r.mu.Unlock()
}

// SetFetchProvider mirrors SetSearchProvider for fetch.
func (r *WebRuntime) SetFetchProvider(id string) {
	r.mu.Lock()
	r.fetchProviderId = id
	r.mu.Unlock()
}

// SetDownloadProvider mirrors SetFetchProvider for download. Same lock
// semantics — called from settings Watch callbacks on live updates.
func (r *WebRuntime) SetDownloadProvider(id string) {
	r.mu.Lock()
	r.downloadProviderId = id
	r.mu.Unlock()
}

// Search resolves the configured (or auto-selected) search provider and
// runs one query, then enforces MaxResults truncation on the result.
// Throws a WebError whose code follows dsh's selection rules verbatim.
func (r *WebRuntime) Search(ctx context.Context, req WebSearchRequest) (WebSearchResult, error) {
	provider, err := r.resolveSearchProvider()
	if err != nil {
		return WebSearchResult{}, err
	}
	result, err := provider.Search(ctx, req)
	if err != nil {
		return WebSearchResult{}, err
	}
	return capSources(result, req.MaxResults), nil
}

// Fetch resolves the configured (or auto-selected) fetch provider and
// runs one retrieval. Throws a WebError on selection failure; provider-
// level errors propagate unchanged.
func (r *WebRuntime) Fetch(ctx context.Context, req WebFetchRequest) (WebFetchResult, error) {
	provider, err := r.resolveFetchProvider()
	if err != nil {
		return WebFetchResult{}, err
	}
	return provider.Fetch(ctx, req)
}

// Download resolves the configured (or auto-selected) download provider
// and runs one retrieval-to-disk. Throws a WebError on selection
// failure; provider-level errors propagate unchanged.
func (r *WebRuntime) Download(ctx context.Context, req WebDownloadRequest) (WebDownloadResult, error) {
	provider, err := r.resolveDownloadProvider()
	if err != nil {
		return WebDownloadResult{}, err
	}
	return provider.Download(ctx, req)
}

// resolveSearchProvider implements the dsh selection rules at call time
// (NOT registration time). Snapshot of the map is taken under read lock
// and released before the provider call, so the call itself runs lock-free.
func (r *WebRuntime) resolveSearchProvider() (WebSearchProvider, error) {
	r.mu.RLock()
	configured := r.searchProviderId
	providers := make(map[string]WebSearchProvider, len(r.searchProviders))
	for k, v := range r.searchProviders {
		providers[k] = v
	}
	r.mu.RUnlock()
	return selectSearchProvider(configured, providers)
}

// resolveFetchProvider mirrors resolveSearchProvider for fetch.
func (r *WebRuntime) resolveFetchProvider() (WebFetchProvider, error) {
	r.mu.RLock()
	configured := r.fetchProviderId
	providers := make(map[string]WebFetchProvider, len(r.fetchProviders))
	for k, v := range r.fetchProviders {
		providers[k] = v
	}
	r.mu.RUnlock()
	return selectFetchProvider(configured, providers)
}

// resolveDownloadProvider mirrors resolveFetchProvider for download.
func (r *WebRuntime) resolveDownloadProvider() (WebDownloadProvider, error) {
	r.mu.RLock()
	configured := r.downloadProviderId
	providers := make(map[string]WebDownloadProvider, len(r.downloadProviders))
	for k, v := range r.downloadProviders {
		providers[k] = v
	}
	r.mu.RUnlock()
	return selectDownloadProvider(configured, providers)
}

// selectSearchProvider applies dsh's selection semantics:
//  1. configuredId registered + available → that provider
//  2. configuredId not registered → WEB_PROVIDER_CONFIGURED_MISSING
//  3. configuredId registered but unavailable → WEB_PROVIDER_CONFIGURED_UNAVAILABLE
//  4. no configuredId, exactly one usable → that provider
//  5. no configuredId, multiple usable → WEB_PROVIDER_AMBIGUOUS
//  6. no usable provider → WEB_PROVIDER_UNAVAILABLE
func selectSearchProvider(configuredId string, providers map[string]WebSearchProvider) (WebSearchProvider, error) {
	if configuredId != "" {
		p, ok := providers[configuredId]
		if !ok {
			return nil, NewWebError(CodeProviderConfiguredMissing,
				fmt.Sprintf("configured web search provider %q is not registered", configuredId), nil)
		}
		if !p.Available() {
			return nil, NewWebError(CodeProviderConfiguredUnavailable,
				fmt.Sprintf("configured web search provider %q is registered but unavailable", configuredId), nil)
		}
		return p, nil
	}
	usable := make([]WebSearchProvider, 0, len(providers))
	for _, p := range providers {
		if p.Available() {
			usable = append(usable, p)
		}
	}
	if len(usable) == 0 {
		return nil, NewWebError(CodeProviderUnavailable,
			"no usable web search provider is registered", nil)
	}
	if len(usable) > 1 {
		ids := make([]string, 0, len(usable))
		for _, p := range usable {
			ids = append(ids, p.ID())
		}
		return nil, NewWebError(CodeProviderAmbiguous,
			fmt.Sprintf("multiple usable web search providers are registered (%v); configure one explicitly", ids), nil)
	}
	return usable[0], nil
}

// selectFetchProvider mirrors selectSearchProvider for fetch.
func selectFetchProvider(configuredId string, providers map[string]WebFetchProvider) (WebFetchProvider, error) {
	if configuredId != "" {
		p, ok := providers[configuredId]
		if !ok {
			return nil, NewWebError(CodeProviderConfiguredMissing,
				fmt.Sprintf("configured web fetch provider %q is not registered", configuredId), nil)
		}
		if !p.Available() {
			return nil, NewWebError(CodeProviderConfiguredUnavailable,
				fmt.Sprintf("configured web fetch provider %q is registered but unavailable", configuredId), nil)
		}
		return p, nil
	}
	usable := make([]WebFetchProvider, 0, len(providers))
	for _, p := range providers {
		if p.Available() {
			usable = append(usable, p)
		}
	}
	if len(usable) == 0 {
		return nil, NewWebError(CodeProviderUnavailable,
			"no usable web fetch provider is registered", nil)
	}
	if len(usable) > 1 {
		ids := make([]string, 0, len(usable))
		for _, p := range usable {
			ids = append(ids, p.ID())
		}
		return nil, NewWebError(CodeProviderAmbiguous,
			fmt.Sprintf("multiple usable web fetch providers are registered (%v); configure one explicitly", ids), nil)
	}
	return usable[0], nil
}

// selectDownloadProvider mirrors selectFetchProvider for download. The
// selection rules are identical (configured-id precedence, then auto-
// select the single usable provider) so a misconfigured bundle fails
// loud at boot via the same WebError codes.
func selectDownloadProvider(configuredId string, providers map[string]WebDownloadProvider) (WebDownloadProvider, error) {
	if configuredId != "" {
		p, ok := providers[configuredId]
		if !ok {
			return nil, NewWebError(CodeProviderConfiguredMissing,
				fmt.Sprintf("configured web download provider %q is not registered", configuredId), nil)
		}
		if !p.Available() {
			return nil, NewWebError(CodeProviderConfiguredUnavailable,
				fmt.Sprintf("configured web download provider %q is registered but unavailable", configuredId), nil)
		}
		return p, nil
	}
	usable := make([]WebDownloadProvider, 0, len(providers))
	for _, p := range providers {
		if p.Available() {
			usable = append(usable, p)
		}
	}
	if len(usable) == 0 {
		return nil, NewWebError(CodeProviderUnavailable,
			"no usable web download provider is registered", nil)
	}
	if len(usable) > 1 {
		ids := make([]string, 0, len(usable))
		for _, p := range usable {
			ids = append(ids, p.ID())
		}
		return nil, NewWebError(CodeProviderAmbiguous,
			fmt.Sprintf("multiple usable web download providers are registered (%v); configure one explicitly", ids), nil)
	}
	return usable[0], nil
}

// capSources truncates Sources to MaxResults when set, and flags
// Truncated. nil MaxResults = no bound. The seam owns this enforcement
// so a provider that over-returns is still bounded for the consumer.
func capSources(result WebSearchResult, maxResults *int) WebSearchResult {
	if maxResults == nil || len(result.Sources) <= *maxResults {
		return result
	}
	clipped := make([]WebSearchSource, *maxResults)
	copy(clipped, result.Sources)
	return WebSearchResult{
		Content:   result.Content,
		Sources:   clipped,
		Truncated: true,
	}
}
