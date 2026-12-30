// Package searchdeepseek is the Go port of @deepseek-ai/dsh-web-search-deepseek:
// a search provider that talks to DeepSeek's Anthropic-compatible Messages
// API with the native `web_search_20250305` server tool. Each search costs
// a model turn, but returns structured result blocks; absence of those
// blocks is an error rather than a prose-scraping fallback.
//
// The wire format and the native http.Client are provider-private and do
// NOT use ctx.llm — the model turn is an isolated auxiliary call that
// never reaches the agent loop.
package searchdeepseek

import (
	"encoding/json"
)

// Defaults mirror dsh constants in web-search-deepseek/src/provider.ts.
const (
	// ProviderID is the registry key (dsh DEEPSEEK_PROVIDER_ID).
	ProviderID = "deepseek-official"
	// DefaultBaseURL is DeepSeek's Anthropic-compatible endpoint, with
	// `/v1` included so the caller appends `/messages`. Distinct from
	// llm-deepseek's chat-completions base; only the API key is shared.
	DefaultBaseURL = "https://api.deepseek.com/anthropic/v1"
	// DefaultModel is the Anthropic-format model name for the search
	// auxiliary call.
	DefaultModel = "deepseek-v4-flash"
	// DefaultAPIVersion is the anthropic-version header value.
	DefaultAPIVersion = "2023-06-01"
	// DefaultMaxTokens is the upper bound on generated tokens for the
	// Messages request.
	DefaultMaxTokens = 4096
	// DefaultMaxUses is the maximum web_search server-tool uses per
	// request.
	DefaultMaxUses = 5
	// UserAgent is the attribution header sent on every request.
	UserAgent = "go-harness/0.1.2-alpha.1"
)

// SearchBaseURLEnv is the env variable naming the search endpoint base.
// Deliberately distinct from $DEEPSEEK_BASE_URL (llm-deepseek's chat base)
// because search speaks Anthropic-compatible while chat speaks OpenAI-
// compatible; one variable cannot serve both.
const SearchBaseURLEnv = "DEEPSEEK_SEARCH_BASE_URL"

// WebSearchResultItem is one web_search_result item inside a
// web_search_tool_result block (dsh WebSearchResultItem). The provider
// extracts url/title/page_age; the snippet is joined from a text block's
// citation keyed by url.
//
// JSON tags are explicit because Anthropic's response shape uses
// snake_case fields; default encoding/json would otherwise leave
// every URL/Title/PageAge field as the zero value and the parser
// would emit sources with no metadata.
type WebSearchResultItem struct {
	Type    string `json:"type"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	PageAge string `json:"page_age"`
}

// WebSearchToolResultBlock is the block type carrying citeable results.
// Content is a slice of WebSearchResultItem (modeled as a flexible slice
// to accommodate provider variations).
type WebSearchToolResultBlock struct {
	Type    string                `json:"type"`
	Content []WebSearchResultItem `json:"content"`
}

// CitationLocation is one citation inside a text block (the snippet source).
type CitationLocation struct {
	Type      string `json:"type"`
	URL       string `json:"url"`
	CitedText string `json:"cited_text"`
}

// TextBlock is a text content block: prose plus per-URL citations.
type TextBlock struct {
	Type      string             `json:"type"`
	Text      string             `json:"text"`
	Citations []CitationLocation `json:"citations"`
}

// ContentBlock is the union of block shapes the provider parses. The
// provider only walks blocks of type web_search_tool_result and text;
// other shapes are ignored. The two pointer fields are mutually
// exclusive: WebSearchResultBlock is set when Type ==
// "web_search_tool_result", TextBlock when Type == "text".
//
// UnmarshalJSON discriminates on the "type" field so a fixture
// response with mixed blocks round-trips correctly; without it,
// encoding/json leaves both pointers nil (Go has no union types)
// and the parser walks an empty content array — which is exactly
// the "no web_search_tool_result blocks" failure mode when DeepSeek
// actually returns the blocks.
type ContentBlock struct {
	// Type discriminates the block shape.
	Type string
	// WebSearchResultBlock is set when Type == "web_search_tool_result".
	WebSearchResultBlock *WebSearchToolResultBlock
	// TextBlock is set when Type == "text".
	TextBlock *TextBlock
}

// UnmarshalJSON dispatches on the "type" field. The body is unmarshaled
// into the matching sub-struct; anything else leaves both pointers
// nil and the parser skips the block.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	// Probe the type field without allocating the rest.
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	b.Type = probe.Type
	switch probe.Type {
	case "web_search_tool_result":
		var block WebSearchToolResultBlock
		if err := json.Unmarshal(data, &block); err != nil {
			return err
		}
		b.WebSearchResultBlock = &block
		b.TextBlock = nil
	case "text":
		var block TextBlock
		if err := json.Unmarshal(data, &block); err != nil {
			return err
		}
		b.TextBlock = &block
		b.WebSearchResultBlock = nil
	default:
		// Unknown block shapes are tolerated — the parser skips them.
		b.WebSearchResultBlock = nil
		b.TextBlock = nil
	}
	return nil
}

// AnthropicResponse is the DeepSeek Anthropic Messages response envelope.
type AnthropicResponse struct {
	Content []ContentBlock
}

// AnthropicError is the best-effort error envelope. The shape varies by
// provider; we tolerate either string or object errors.
type AnthropicError struct {
	Error   *AnErrorObject
	Message string
}

// AnErrorObject is the structured-error alternative (dsh
// `{type, message}` shape).
type AnErrorObject struct {
	Type    string
	Message string
}
