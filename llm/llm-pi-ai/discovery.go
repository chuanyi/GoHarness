package piai

// Model discovery for the Models page "fetch models" action (dsh
// llm-pi-ai discovery.ts). pi-ai ships no installed catalog in this port, so
// models always come from the endpoint's listing: GET <baseURL>/models for
// OpenAI protocols, <root>/v1/models?limit=1000 for Anthropic Messages.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"go-harness/llm/llm"
)

// listableProtocols are the wire protocols whose model listing this build
// can read (dsh LISTABLE_PROTOCOLS).
var listableProtocols = map[string]bool{
	"anthropic-messages": true,
	"openai-completions": true,
	"openai-responses":   true,
}

const (
	anthropicVersion       = "2023-06-01"
	anthropicModelLimit    = 1000
	maxDiscoveryReplyBytes = 4 * 1024 * 1024
)

// storedDiscoveryProfile is what a saved route contributes to a probe.
type storedDiscoveryProfile struct {
	baseURL string
	api     string
	headers map[string]string
	apiKey  func() (string, bool)
}

// discoverModels lists an endpoint's models. A key typed into the form
// (req.APIKey) wins over the stored route's credential; the request's
// baseURL / api win over the stored route's. A draft without a protocol is
// asked as OpenAI Chat Completions, the shape gateways overwhelmingly speak.
func discoverModels(ctx context.Context, client *http.Client, req llm.ModelDiscoveryRequest, stored *storedDiscoveryProfile) ([]llm.DiscoveredModel, error) {
	baseURL, api := req.BaseURL, req.API
	if stored != nil {
		if baseURL == "" {
			baseURL = stored.baseURL
		}
		if api == "" {
			api = stored.api
		}
	}
	if baseURL == "" {
		return nil, fmt.Errorf("pi-ai ships no catalog for provider %q, so its models can only come from its endpoint; set a baseURL, or enter this provider's models by hand", req.Provider)
	}
	if api == "" {
		api = "openai-completions"
	}
	if !listableProtocols[api] {
		return nil, fmt.Errorf("pi-ai protocol %q has no model listing this build can read; enter this provider's models by hand", api)
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" && stored != nil && stored.apiKey != nil {
		if v, ok := stored.apiKey(); ok {
			apiKey = strings.TrimSpace(v)
		}
	}
	if strings.ContainsAny(apiKey, "\r\n\x00") {
		return nil, fmt.Errorf("this provider's API key contains characters no HTTP header can carry; paste the raw key only")
	}

	url := listingURL(baseURL, api)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("模型目录获取失败，请检查 API 地址和网络，也可手填模型 ID")
	}
	if stored != nil {
		for k, v := range stored.headers {
			httpReq.Header.Set(k, v)
		}
	}
	httpReq.Header.Set("accept", "application/json")
	if api == "anthropic-messages" {
		httpReq.Header.Set("anthropic-version", anthropicVersion)
		if apiKey != "" {
			httpReq.Header.Set("x-api-key", apiKey)
		}
	} else if apiKey != "" {
		httpReq.Header.Set("authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("model discovery aborted by caller")
		}
		return nil, fmt.Errorf("模型目录获取失败，请检查 API 地址和网络，也可手填模型 ID")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			hint = "; check the API key"
		}
		return nil, fmt.Errorf("模型目录 HTTP %d%s，可手填模型 ID", resp.StatusCode, hint)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryReplyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("模型目录获取失败，请检查 API 地址和网络，也可手填模型 ID")
	}
	if len(body) > maxDiscoveryReplyBytes {
		return nil, fmt.Errorf("模型目录超过 %d bytes", maxDiscoveryReplyBytes)
	}
	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("模型目录格式错误，可手填模型 ID")
	}
	return readListing(parsed)
}

// listingURL is <base>/models, or the Anthropic root's /v1/models.
func listingURL(baseURL, api string) string {
	base := strings.TrimRight(baseURL, "/")
	if api != "anthropic-messages" {
		return base + "/models"
	}
	root := strings.TrimSuffix(base, "/v1")
	return fmt.Sprintf("%s/v1/models?limit=%d", root, anthropicModelLimit)
}

// readListing reads an OpenAI-style {data: [...]} or a keyed {models: {...}}
// listing, taking the first usable id / name / capacity field of each entry.
func readListing(body any) ([]llm.DiscoveredModel, error) {
	listing, _ := body.(map[string]any)
	type entry struct {
		key string
		raw map[string]any
	}
	var entries []entry
	if data, ok := listing["data"].([]any); ok {
		for _, raw := range data {
			m, _ := raw.(map[string]any)
			entries = append(entries, entry{raw: m})
		}
	} else if models, ok := listing["models"].(map[string]any); ok {
		// Go maps drop the listing's key order; sort for a stable result.
		keys := make([]string, 0, len(models))
		for k := range models {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if m, ok := models[k].(map[string]any); ok {
				entries = append(entries, entry{key: k, raw: m})
			}
		}
	} else {
		return nil, fmt.Errorf(`the endpoint's model listing has neither a "data" array nor a "models" object; enter this provider's models by hand`)
	}
	out := make([]llm.DiscoveredModel, 0, len(entries))
	for _, e := range entries {
		id := firstLabel(e.key, e.raw["id"])
		if id == "" {
			continue
		}
		name := firstLabel(e.raw["name"], e.raw["display_name"], e.raw["displayName"])
		if name == "" {
			name = id
		}
		limit, _ := e.raw["limit"].(map[string]any)
		top, _ := e.raw["top_provider"].(map[string]any)
		out = append(out, llm.DiscoveredModel{
			ID:   id,
			Name: name,
			ContextWindow: firstCapacity(e.raw["contextWindow"], e.raw["context_window"],
				e.raw["context_length"], e.raw["max_input_tokens"], limit["context"]),
			MaxTokens: firstCapacity(e.raw["maxOutputTokens"], e.raw["max_output_tokens"],
				e.raw["maxTokens"], e.raw["max_tokens"], limit["output"], top["max_completion_tokens"]),
		})
	}
	return out, nil
}

func firstLabel(candidates ...any) string {
	for _, c := range candidates {
		if s, ok := c.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// firstCapacity returns the first positive integer candidate (JSON numbers
// decode as float64), or 0.
func firstCapacity(candidates ...any) int {
	for _, c := range candidates {
		if f, ok := c.(float64); ok && f > 0 && f == float64(int(f)) {
			return int(f)
		}
	}
	return 0
}
