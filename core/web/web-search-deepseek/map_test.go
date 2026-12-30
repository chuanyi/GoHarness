package searchdeepseek

import (
	"testing"

	"go-harness/core/web"
)

func TestMapAnthropicResponse_HappyPath(t *testing.T) {
	resp := AnthropicResponse{
		Content: []ContentBlock{
			{
				Type: "web_search_tool_result",
				WebSearchResultBlock: &WebSearchToolResultBlock{
					Type: "web_search_tool_result",
					Content: []WebSearchResultItem{
						{Type: "web_search_result", URL: "https://a/", Title: "A", PageAge: "2026-08-01"},
						{Type: "web_search_result", URL: "https://b/", Title: "B"},
					},
				},
			},
			{
				Type: "text",
				TextBlock: &TextBlock{
					Type: "text",
					Text: "Here is what I found.",
					Citations: []CitationLocation{
						{Type: "web_search_result_location", URL: "https://a/", CitedText: "Snippet A"},
						{Type: "web_search_result_location", URL: "https://b/", CitedText: "Snippet B"},
					},
				},
			},
		},
	}
	got, err := mapAnthropicResponse(resp)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if len(got.Sources) != 2 {
		t.Fatalf("len(Sources) = %d, want 2", len(got.Sources))
	}
	if got.Sources[0].URL != "https://a/" {
		t.Errorf("Sources[0].URL = %q", got.Sources[0].URL)
	}
	if got.Sources[0].Title == nil || *got.Sources[0].Title != "A" {
		t.Errorf("Sources[0].Title = %+v", got.Sources[0].Title)
	}
	if got.Sources[0].Snippet == nil || *got.Sources[0].Snippet != "Snippet A" {
		t.Errorf("Sources[0].Snippet = %+v", got.Sources[0].Snippet)
	}
	if got.Sources[0].PublishedAt == nil || *got.Sources[0].PublishedAt != "2026-08-01" {
		t.Errorf("Sources[0].PublishedAt = %+v", got.Sources[0].PublishedAt)
	}
	if got.Truncated {
		t.Errorf("Truncated = true, want false (provider never truncates)")
	}
}

func TestMapAnthropicResponse_DedupesByURL(t *testing.T) {
	resp := AnthropicResponse{
		Content: []ContentBlock{
			{
				Type: "web_search_tool_result",
				WebSearchResultBlock: &WebSearchToolResultBlock{
					Type: "web_search_tool_result",
					Content: []WebSearchResultItem{
						{URL: "https://a/"},
						{URL: "https://a/"}, // duplicate
						{URL: "https://b/"},
					},
				},
			},
		},
	}
	got, err := mapAnthropicResponse(resp)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if len(got.Sources) != 2 {
		t.Fatalf("dedupe: len = %d, want 2", len(got.Sources))
	}
}

func TestMapAnthropicResponse_NoToolResultBlock(t *testing.T) {
	resp := AnthropicResponse{
		Content: []ContentBlock{
			{Type: "text", TextBlock: &TextBlock{Type: "text", Text: "no results"}},
		},
	}
	_, err := mapAnthropicResponse(resp)
	var we *web.WebError
	if !errAs(err, &we) {
		t.Fatalf("expected WebError, got %v", err)
	}
	if we.Code != web.CodeProviderError {
		t.Fatalf("code = %q, want %q", we.Code, web.CodeProviderError)
	}
}

func TestMapAnthropicResponse_EmptySources(t *testing.T) {
	resp := AnthropicResponse{
		Content: []ContentBlock{
			{
				Type:                 "web_search_tool_result",
				WebSearchResultBlock: &WebSearchToolResultBlock{Type: "web_search_tool_result"},
			},
		},
	}
	_, err := mapAnthropicResponse(resp)
	var we *web.WebError
	if !errAs(err, &we) {
		t.Fatalf("expected WebError, got %v", err)
	}
	if we.Code != web.CodeProviderError {
		t.Fatalf("code = %q, want %q", we.Code, web.CodeProviderError)
	}
}

func TestCitationSnippets_FirstOccurrenceWins(t *testing.T) {
	blocks := []ContentBlock{
		{Type: "text", TextBlock: &TextBlock{
			Type: "text",
			Citations: []CitationLocation{
				{URL: "https://a/", CitedText: "first"},
				{URL: "https://a/", CitedText: "second"},
			},
		}},
	}
	got := citationSnippets(blocks)
	if got["https://a/"] != "first" {
		t.Fatalf("first-occurrence should win; got %q", got["https://a/"])
	}
}

func TestCitationSnippets_SkipsEmptyFields(t *testing.T) {
	blocks := []ContentBlock{
		{Type: "text", TextBlock: &TextBlock{
			Type: "text",
			Citations: []CitationLocation{
				{URL: "", CitedText: "x"},
				{URL: "https://a/", CitedText: ""},
			},
		}},
	}
	got := citationSnippets(blocks)
	if len(got) != 0 {
		t.Fatalf("expected empty map; got %+v", got)
	}
}

func TestIsPositiveInteger(t *testing.T) {
	cases := []struct {
		v    int
		want bool
	}{
		{1, true},
		{5, true},
		{0, false},
		{-1, false},
	}
	for _, c := range cases {
		got := isPositiveInteger(c.v)
		if got != c.want {
			t.Errorf("isPositiveInteger(%d) = %v, want %v", c.v, got, c.want)
		}
	}
}

func TestBuildOptionsFromSettings_DefaultsAreApplied(t *testing.T) {
	defaults := Config{
		APIKeyEnv: "DEEPSEEK_API_KEY",
		BaseURL:   DefaultBaseURL,
		Model:     DefaultModel,
		MaxTokens: DefaultMaxTokens,
		MaxUses:   DefaultMaxUses,
	}
	got := buildOptionsFromSettings(defaults, nil)
	if got.APIKeyEnv != "DEEPSEEK_API_KEY" {
		t.Errorf("APIKeyEnv = %q", got.APIKeyEnv)
	}
	if got.BaseURL != DefaultBaseURL {
		t.Errorf("BaseURL = %q", got.BaseURL)
	}
	if got.Model != DefaultModel {
		t.Errorf("Model = %q", got.Model)
	}
}

func TestBuildOptionsFromSettings_OverridesApply(t *testing.T) {
	defaults := Config{
		APIKeyEnv: "DEEPSEEK_API_KEY",
		BaseURL:   DefaultBaseURL,
		Model:     DefaultModel,
		MaxTokens: DefaultMaxTokens,
		MaxUses:   DefaultMaxUses,
	}
	section := map[string]any{
		"model":     "deepseek-v5-flash",
		"maxTokens": 8192,
		"baseURL":   "https://example.com/v2",
	}
	got := buildOptionsFromSettings(defaults, section)
	if got.Model != "deepseek-v5-flash" {
		t.Errorf("Model override not applied: %q", got.Model)
	}
	if got.MaxTokens != 8192 {
		t.Errorf("MaxTokens override not applied: %d", got.MaxTokens)
	}
	if got.BaseURL != "https://example.com/v2" {
		t.Errorf("BaseURL override not applied: %q", got.BaseURL)
	}
	if got.APIKeyEnv != "DEEPSEEK_API_KEY" {
		t.Errorf("APIKeyEnv should retain default; got %q", got.APIKeyEnv)
	}
}

func TestValidateDeepseekSettings_AcceptsEmpty(t *testing.T) {
	if err := validateDeepseekSettings(map[string]any{}); err != nil {
		t.Fatalf("empty section should be accepted: %v", err)
	}
}

func TestValidateDeepseekSettings_RejectsBadTypes(t *testing.T) {
	cases := []map[string]any{
		{"maxTokens": "not-a-number"},
		{"maxUses": -1},
		{"baseURL": 42},
	}
	for _, c := range cases {
		if err := validateDeepseekSettings(c); err == nil {
			t.Errorf("expected error for %+v", c)
		}
	}
}

// errAs is a tiny errors.As shim so the test file doesn't need errors.
func errAs(err error, target **web.WebError) bool {
	for err != nil {
		if we, ok := err.(*web.WebError); ok {
			*target = we
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
