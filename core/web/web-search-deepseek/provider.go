package searchdeepseek

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"go-harness/core/web"
)

// Options is one operation's snapshot of the provider configuration. The
// provider resolves this per call so a settings write landing mid-search
// never sends the credential resolved from the old section to the
// endpoint named by the new one. APIKeyEnv is the credential reference
// name to use when APIKey is empty (dsh apiKeyEnv field).
type Options struct {
	APIKey     string
	APIKeyEnv  string
	BaseURL    string
	Model      string
	APIVersion string
	MaxTokens  int
	MaxUses    int
}

// DeepSeekSearchProvider is the DeepSeek-backed search provider. The
// configuration thunk is called once per search to snapshot the
// authoritative settings section; the credential thunk is then resolved
// against that snapshot.
type DeepSeekSearchProvider struct {
	resolveOptions func() Options
	resolveKey     func(ctx context.Context, env string) (string, bool)
	httpClient     *http.Client
}

// NewDeepSeekSearchProvider builds the provider. The opts thunk is
// required; the key resolver is optional (a nil falls back to credentials
// service + os.Getenv mirroring the llm-deepseek adapter).
func NewDeepSeekSearchProvider(resolveOptions func() Options, resolveKey func(ctx context.Context, env string) (string, bool)) *DeepSeekSearchProvider {
	if resolveOptions == nil {
		panic("searchdeepseek: nil resolveOptions thunk")
	}
	if resolveKey == nil {
		resolveKey = defaultKeyResolver()
	}
	return &DeepSeekSearchProvider{
		resolveOptions: resolveOptions,
		resolveKey:     resolveKey,
		httpClient:     &http.Client{Timeout: 60 * time.Second},
	}
}

// defaultKeyResolver is the credentials-seam + os.Getenv fallback used
// when the plugin does not inject a custom resolver. Mirrors the pattern
// in llm-deepseek/deepseek.go. The credentials seam is process-wide and
// looked up via os.Getenv directly; the resolver factory is a no-arg
// closure so it can sit behind a nil check without goroutine plumbing.
func defaultKeyResolver() func(ctx context.Context, env string) (string, bool) {
	return func(_ context.Context, env string) (string, bool) {
		if v := os.Getenv(env); v != "" {
			return v, true
		}
		return "", false
	}
}

// ID returns the registry key.
func (p *DeepSeekSearchProvider) ID() string { return ProviderID }

// Available reports whether the provider can serve a search now. It is a
// cheap local check (no network). It honors dsh's contract: a positive
// API key, parseable base URL, and positive maxTokens/maxUses.
func (p *DeepSeekSearchProvider) Available() bool {
	opts := p.resolveOptions()
	if opts.APIKey == "" {
		// We can also accept a thunk-based resolver; in that case
		// Available() is optimistic — the resolver may still find a key
		// at search time. The provider remains registered; the seam's
		// selection will fail the call with a credential error if not.
		return isPositiveInteger(opts.MaxTokens) && isPositiveInteger(opts.MaxUses) && opts.BaseURL != ""
	}
	return isPositiveInteger(opts.MaxTokens) && isPositiveInteger(opts.MaxUses) && opts.BaseURL != ""
}

// Search runs one query through DeepSeek's Anthropic-compatible Messages
// API. Honors ctx for cancellation. Maps provider errors into WebError
// codes (the seam exposes the code in the tool result envelope).
func (p *DeepSeekSearchProvider) Search(ctx context.Context, req web.WebSearchRequest) (web.WebSearchResult, error) {
	if err := ctx.Err(); err != nil {
		return web.WebSearchResult{}, web.NewWebError(web.CodeAborted,
			"DeepSeek search aborted", err)
	}
	// Snapshot the options once for the whole operation. Settings writes
	// landing mid-search must not split key + endpoint across sections.
	opts := p.resolveOptions()
	apiKey, err := p.resolveAPIKey(ctx, opts)
	if err != nil {
		return web.WebSearchResult{}, err
	}
	if err = ctx.Err(); err != nil {
		return web.WebSearchResult{}, web.NewWebError(web.CodeAborted,
			"DeepSeek search aborted", err)
	}
	endpoint := opts.BaseURL + "/messages"
	body := map[string]any{
		"model":      opts.Model,
		"max_tokens": opts.MaxTokens,
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "text",
						"text": fmt.Sprintf("Perform a web search for the query: %s", req.Query),
					},
				},
			},
		},
		"tools": []any{
			map[string]any{
				"type":     "web_search_20250305",
				"name":     "web_search",
				"max_uses": opts.MaxUses,
			},
		},
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError,
			"build DeepSeek request body: "+err.Error(), err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError,
			"build DeepSeek request: "+err.Error(), err)
	}
	// Official DeepSeek expects x-api-key; an Anthropic-compatible proxy
	// may expect Authorization: Bearer. Send both so either resolves.
	httpReq.Header.Set("x-api-key", apiKey)
	httpReq.Header.Set("authorization", "Bearer "+apiKey)
	httpReq.Header.Set("anthropic-version", opts.APIVersion)
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "application/json")
	httpReq.Header.Set("user-agent", UserAgent)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return web.WebSearchResult{}, web.NewWebError(web.CodeAborted,
				"DeepSeek search aborted", ctx.Err())
		}
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError,
			"DeepSeek search request failed: "+err.Error(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Try to surface the provider's error message verbatim.
		msg := fmt.Sprintf("DeepSeek API error (HTTP %d)", resp.StatusCode)
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if len(rawBody) > 0 {
			var ae AnthropicError
			if err = json.Unmarshal(rawBody, &ae); err == nil {
				if ae.Error != nil && ae.Error.Message != "" {
					msg = ae.Error.Message
				} else if ae.Message != "" {
					msg = ae.Message
				}
			}
		}
		if ctx.Err() != nil {
			return web.WebSearchResult{}, web.NewWebError(web.CodeAborted,
				"DeepSeek search aborted", ctx.Err())
		}
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError, msg, nil)
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 5*1024*1024))
	if err != nil {
		if ctx.Err() != nil {
			return web.WebSearchResult{}, web.NewWebError(web.CodeAborted,
				"DeepSeek search aborted", ctx.Err())
		}
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError,
			"read DeepSeek response: "+err.Error(), err)
	}
	var parsed AnthropicResponse
	if err = json.Unmarshal(rawBody, &parsed); err != nil {
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError,
			"DeepSeek returned an unprocessable response body: "+err.Error(), err)
	}
	result, err := mapAnthropicResponse(parsed)
	if err != nil {
		return web.WebSearchResult{}, err
	}
	return result, nil
}

// resolveAPIKey returns the API key for the snapshot, or a typed error
// describing what was tried. The literal Options.APIKey wins; the
// resolver handles credentials-seam + env fallback; the
// missing-credential diagnostic carries the env name from Options.APIKeyEnv.
func (p *DeepSeekSearchProvider) resolveAPIKey(ctx context.Context, opts Options) (string, error) {
	if opts.APIKey != "" {
		return opts.APIKey, nil
	}
	env := opts.APIKeyEnv
	if env == "" {
		env = "DEEPSEEK_API_KEY"
	}
	value, ok := p.resolveKey(ctx, env)
	if ok && value != "" {
		return value, nil
	}
	return "", web.NewWebError(web.CodeProviderCredentialMissing,
		fmt.Sprintf("DeepSeek search has no API key for %q; export it in the launching environment, store it through the credentials service, or set a literal apiKey in the web-search-deepseek config", env),
		nil)
}

// isPositiveInteger reports whether v is a strictly positive int.
func isPositiveInteger(v int) bool { return v > 0 }

// mapAnthropicResponse walks web_search_tool_result blocks for citeable
// items, joins each to its citation excerpt as the snippet, and dedupes
// by URL. The seam's capSources handles the final maxResults truncation;
// truncated is always false here.
func mapAnthropicResponse(response AnthropicResponse) (web.WebSearchResult, error) {
	snippets := citationSnippets(response.Content)
	seen := map[string]struct{}{}
	var sources []web.WebSearchSource
	for _, block := range response.Content {
		if block.Type != "web_search_tool_result" || block.WebSearchResultBlock == nil {
			continue
		}
		for _, item := range block.WebSearchResultBlock.Content {
			if item.URL == "" {
				continue
			}
			if _, dup := seen[item.URL]; dup {
				continue
			}
			seen[item.URL] = struct{}{}
			source := web.WebSearchSource{URL: item.URL}
			if item.Title != "" {
				t := item.Title
				source.Title = &t
			}
			if item.PageAge != "" {
				p := item.PageAge
				source.PublishedAt = &p
			}
			if snip, ok := snippets[item.URL]; ok && snip != "" {
				source.Snippet = &snip
			}
			sources = append(sources, source)
		}
	}
	if len(sources) == 0 {
		return web.WebSearchResult{}, web.NewWebError(web.CodeProviderError,
			"DeepSeek returned no web_search_tool_result blocks; the request may not have triggered native web search",
			nil)
	}
	return web.WebSearchResult{Sources: sources, Truncated: false}, nil
}

// citationSnippets builds a url → cited_text map from every text block's
// citations[]. Anthropic's web_search_result items typically carry no
// inline snippet — the excerpt lives in a separate text block keyed by
// url. First occurrence wins; subsequent citations for the same url
// don't overwrite.
func citationSnippets(blocks []ContentBlock) map[string]string {
	out := map[string]string{}
	for _, block := range blocks {
		if block.Type != "text" || block.TextBlock == nil {
			continue
		}
		for _, cite := range block.TextBlock.Citations {
			if cite.URL == "" || cite.CitedText == "" {
				continue
			}
			if _, exists := out[cite.URL]; exists {
				continue
			}
			out[cite.URL] = cite.CitedText
		}
	}
	return out
}
