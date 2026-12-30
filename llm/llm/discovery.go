package llm

import (
	"context"
	"fmt"
)

// ModelDiscoveryRequest names what to list (dsh LlmModelDiscoveryRequest):
// a configured route, an endpoint, or both. APIKey is a key typed into the
// settings form that has not been saved yet; it wins over the stored one.
type ModelDiscoveryRequest struct {
	Provider string `json:"provider,omitempty"`
	BaseURL  string `json:"baseURL,omitempty"`
	API      string `json:"api,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
}

// DiscoveredModel is one listed model (dsh LlmDiscoveredModel).
type DiscoveredModel struct {
	ID              string   `json:"id"`
	Name            string   `json:"name,omitempty"`
	ContextWindow   int      `json:"contextWindow,omitempty"`
	MaxTokens       int      `json:"maxTokens,omitempty"`
	InputModalities []string `json:"inputModalities,omitempty"`
}

// DiscoverFunc lists the models an adapter's settings namespace can offer.
type DiscoverFunc func(ctx context.Context, req ModelDiscoveryRequest) ([]DiscoveredModel, error)

// RegisterModelDiscovery installs the model listing for one provider
// settings namespace (dsh LlmRuntime.registerModelDiscovery). A namespace
// takes one discovery; the returned func removes it.
func (rt *LlmRuntime) RegisterModelDiscovery(settingsNs string, fn DiscoverFunc) (func(), error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.discoveries == nil {
		rt.discoveries = map[string]DiscoverFunc{}
	}
	if _, taken := rt.discoveries[settingsNs]; taken {
		return nil, fmt.Errorf("llm: model discovery for %q is already registered", settingsNs)
	}
	rt.discoveries[settingsNs] = fn
	return func() {
		rt.mu.Lock()
		delete(rt.discoveries, settingsNs)
		rt.mu.Unlock()
	}, nil
}

// DiscoverModels asks a settings namespace's discovery for its models (dsh
// LlmRuntime.discoverModels): the request must name a route or a baseURL;
// entries without an id and repeated ids are dropped.
func (rt *LlmRuntime) DiscoverModels(ctx context.Context, settingsNs string, req ModelDiscoveryRequest) ([]DiscoveredModel, error) {
	rt.mu.RLock()
	fn := rt.discoveries[settingsNs]
	rt.mu.RUnlock()
	if fn == nil {
		return nil, fmt.Errorf("no model discovery is registered for %q", settingsNs)
	}
	if req.Provider == "" && req.BaseURL == "" {
		return nil, fmt.Errorf("model discovery needs a provider route or a baseURL")
	}
	listed, err := fn(ctx, req)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]DiscoveredModel, 0, len(listed))
	for _, m := range listed {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	return out, nil
}
