package llm

import "context"

// Advisory model catalog seam (the Go port of the dsh
// llm-model-catalog-and-acp-selection design). An adapter MAY describe its
// provider routes and advertise models; the results are advisory — an adapter
// can still accept unlisted model ids, and consumers must treat catalog
// absence as "not advertised", never as "invalid request". Nothing here
// changes Stream() routing.

// ProviderInfo is display metadata for one registered provider route
// (dsh LlmProviderInfo).
type ProviderInfo struct {
	// ID is the provider route key used by GenerateOptions.Provider.
	ID string `json:"id"`
	// Name is the human-readable provider name for selectors and diagnostics.
	Name string `json:"name"`
}

// Model modalities (dsh ModelModalityMap keys).
const (
	ModalityText  = "text"
	ModalityImage = "image"
)

// ModelInfo is one adapter-discovered model (dsh LlmModelInfo). Catalog
// membership is advisory, not request validation.
type ModelInfo struct {
	// Provider is the route that owns this model entry; must equal the queried
	// provider.
	Provider string `json:"provider"`
	// ID is the model id passed to GenerateOptions.Model.
	ID string `json:"id"`
	// Name is the human-readable model name for selectors.
	Name string `json:"name"`
	// Description is an optional user-facing distinction.
	Description string `json:"description,omitempty"`
	// InputModalities are accepted request modalities; nil means unknown.
	InputModalities []string `json:"inputModalities,omitempty"`
}

// ReasoningEffortInfo is display metadata for one adapter-owned reasoning
// effort (dsh LlmReasoningEffortInfo).
type ReasoningEffortInfo struct {
	// ID is the opaque stable value accepted by GenerateOptions.ReasoningEffort.
	ID string `json:"id"`
	// Name is the human-readable effort name.
	Name string `json:"name"`
	// Description is an optional user-facing distinction.
	Description string `json:"description,omitempty"`
}

// ModelReasoningInfo is the selectable reasoning efforts for one exact
// provider/model route (dsh LlmModelReasoningInfo).
type ModelReasoningInfo struct {
	// Efforts are supported efforts in adapter-preferred display order.
	Efforts []ReasoningEffortInfo `json:"efforts"`
	// DefaultEffort is materialized into requests when callers omit an effort;
	// empty preserves the provider's own default.
	DefaultEffort string `json:"defaultEffort,omitempty"`
}

// ModelContext is the provider-owned context capacity for one exact route
// (dsh LlmModelContext).
type ModelContext struct {
	// ContextWindow is the maximum combined request and response context in
	// tokens.
	ContextWindow int `json:"contextWindow"`
}

// ResolvedModelInfo is exact-route model metadata resolved by the owning
// adapter (dsh LlmResolvedModelInfo).
type ResolvedModelInfo struct {
	ModelInfo
	// Context is the provider-owned context capacity when known.
	Context *ModelContext `json:"context,omitempty"`
	// DefaultMaxTokens is the adapter-configured per-request output cap
	// materialized when callers omit one.
	DefaultMaxTokens int `json:"defaultMaxTokens,omitempty"`
	// Reasoning is the adapter-owned selectable reasoning levels when exposed.
	Reasoning *ModelReasoningInfo `json:"reasoning,omitempty"`
}

// CatalogAdapter is the optional capability an Adapter implements to describe
// its routes and models. The runtime type-asserts for it; an adapter that
// does not implement it gets the neutral defaults (provider named after its
// route, no models advertised, exact metadata = id only).
type CatalogAdapter interface {
	// ProviderInfo describes one provider route owned by this adapter. The
	// returned id must equal provider.
	ProviderInfo(provider string) ProviderInfo
	// ListModels returns models this adapter can currently advertise for one
	// owned provider, in adapter-preferred order. Advisory: the adapter may
	// still accept unlisted ids.
	ListModels(ctx context.Context, provider string) ([]ModelInfo, error)
	// ResolveModel resolves all metadata available for one exact model. This
	// query is independent of the advisory catalog and does not validate
	// request routing.
	ResolveModel(ctx context.Context, provider, model string) (ResolvedModelInfo, error)
}

// providerInfoOf returns the adapter's provider metadata or the neutral
// default {provider, provider}.
func providerInfoOf(adapter Adapter, provider string) ProviderInfo {
	if ca, ok := adapter.(CatalogAdapter); ok {
		info := ca.ProviderInfo(provider)
		if info.ID == provider && info.Name != "" {
			return info
		}
	}
	return ProviderInfo{ID: provider, Name: provider}
}
