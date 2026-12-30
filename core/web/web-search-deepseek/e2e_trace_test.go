//go:build e2e
// +build e2e

// Package searchdeepseek_test exercises DeepSeekSearchProvider end-to-end
// against an httptest server that captures the wire request and serves
// a fixture response. Two scenarios trace the protocol mismatch that
// surfaces as "DeepSeek returned no web_search_tool_result blocks":
//
//   - "mock-with-blocks":  fixture returns proper web_search_tool_result
//     blocks; if the parser finds them, the wire-format parse path is
//     verified end-to-end.
//   - "mock-text-only":   fixture returns a plain text completion; this
//     reproduces the user's "no tool_result blocks" error and confirms
//     the parser's diagnostic.
//
// Run with: go test -tags e2e -run TestE2E_DeepSeekProvider ./core/web/web-search-deepseek/...
package searchdeepseek_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-harness/core/web"
	"go-harness/core/web/web-search-deepseek"
)

// deepSeekTrace is a structured trace of one provider call.
type deepSeekTrace struct {
	capturedRequest *http.Request
	capturedBody    []byte
	capturedHeaders http.Header
	status          int
	result          *web.WebSearchResult
	err             error
}

// runOneSearch builds a provider pointing at a mock server that
// captures every byte of the request, runs one Search, and returns a
// structured trace. The handler body parameter lets each test fix
// the response shape without rebuilding the harness.
func runOneSearch(t *testing.T, handler http.HandlerFunc, mutate func(*searchdeepseek.Options)) deepSeekTrace {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	opts := searchdeepseek.Options{
		APIKey:     "test-key",
		BaseURL:    server.URL,
		Model:      "deepseek-v4-flash",
		APIVersion: "2023-06-01",
		MaxTokens:  4096,
		MaxUses:    5,
	}
	mutate(&opts)

	provider := searchdeepseek.NewDeepSeekSearchProvider(
		func() searchdeepseek.Options { return opts },
		nil,
	)

	result, err := provider.Search(context.Background(), web.WebSearchRequest{
		Query: "What's the weather today?",
	})
	return deepSeekTrace{
		capturedRequest: lastReq,
		capturedBody:    lastBody,
		capturedHeaders: lastHeaders,
		status:          lastStatus,
		result:          resultAsPtr(result),
		err:             err,
	}
}

// lastReq/lastBody/lastHeaders/lastStatus are package-level scratch the
// mock handler writes into and runOneSearch reads. Each call resets
// them at the start of the handler so concurrent tests are safe.
var (
	lastReq     *http.Request
	lastBody    []byte
	lastHeaders http.Header
	lastStatus  int
)

func captureHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lastReq = r
		bodyBytes, _ := io.ReadAll(r.Body)
		lastBody = bodyBytes
		lastHeaders = r.Header.Clone()
		lastStatus = status
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// dumpRequest pretty-prints the captured request for one test log.
func dumpRequest(t *testing.T, trace deepSeekTrace) {
	t.Helper()
	t.Logf("=== Wire request sent ===")
	if trace.capturedRequest != nil {
		t.Logf("Method: %s", trace.capturedRequest.Method)
		t.Logf("URL:    %s", trace.capturedRequest.URL.String())
	}
	if trace.capturedHeaders != nil {
		t.Logf("Headers:")
		for k, v := range trace.capturedHeaders {
			switch k {
			case "Authorization", "X-Api-Key":
				t.Logf("  %s: REDACTED", k)
			default:
				t.Logf("  %s: %v", k, v)
			}
		}
	}
	t.Logf("Body:")
	var pretty map[string]any
	if err := json.Unmarshal(trace.capturedBody, &pretty); err == nil {
		out, _ := json.MarshalIndent(pretty, "  ", "  ")
		t.Logf("  %s", string(out))
	} else {
		t.Logf("  %s", string(trace.capturedBody))
	}
	t.Logf("Mock responded with HTTP %d", trace.status)
}

func dumpResult(t *testing.T, trace deepSeekTrace) {
	t.Helper()
	t.Logf("=== Provider result ===")
	if trace.err != nil {
		t.Logf("Err: %v", trace.err)
		if we, ok := trace.err.(*web.WebError); ok {
			t.Logf("  Code:    %s", we.Code)
			t.Logf("  Message: %s", we.Message)
		}
		return
	}
	t.Logf("Sources count: %d", len(trace.result.Sources))
	for i, s := range trace.result.Sources {
		t.Logf("  [%d] %s", i, s.URL)
		if s.Title != nil {
			t.Logf("      title:    %s", *s.Title)
		}
		if s.Snippet != nil {
			t.Logf("      snippet:  %s", *s.Snippet)
		}
		if s.PublishedAt != nil {
			t.Logf("      pubDate: %s", *s.PublishedAt)
		}
	}
}

// TestE2E_DeepSeekProvider_MockWithToolBlocks verifies the wire
// request shape and parser against a fixture response that DOES
// include web_search_tool_result blocks. If this passes end-to-end,
// the parser is correct and any "no blocks" error is upstream.
func TestE2E_DeepSeekProvider_MockWithToolBlocks(t *testing.T) {
	handler := captureHandler(200, `{
		"id": "msg_test_with_blocks",
		"type": "message",
		"role": "assistant",
		"content": [
			{
				"type": "web_search_tool_result",
				"tool_use_id": "srvtoolu_test",
				"content": [
					{"type": "web_search_result", "url": "https://example.com/a", "title": "Page A", "page_age": "2026-09-01"},
					{"type": "web_search_result", "url": "https://example.com/b", "title": "Page B"}
				]
			},
			{
				"type": "text",
				"text": "Result A [1] and result B [2].",
				"citations": [
					{"type": "web_search_result_location", "url": "https://example.com/a", "cited_text": "snippet A"},
					{"type": "web_search_result_location", "url": "https://example.com/b", "cited_text": "snippet B"}
				]
			}
		],
		"model": "deepseek-v4-flash",
		"stop_reason": "end_turn",
		"usage": {"input_tokens": 50, "output_tokens": 30}
	}`)
	trace := runOneSearch(t, handler, func(*searchdeepseek.Options) {})
	dumpRequest(t, trace)
	dumpResult(t, trace)
	// Expectation: parser extracts 2 sources, with snippets from
	// text-block citations.
	if trace.err != nil {
		t.Fatalf("expected success, got: %v", trace.err)
	}
	if len(trace.result.Sources) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(trace.result.Sources))
	}
	if got := *trace.result.Sources[0].Title; got != "Page A" {
		t.Errorf("Sources[0].Title = %q, want Page A", got)
	}
	if got := *trace.result.Sources[0].Snippet; got != "snippet A" {
		t.Errorf("Sources[0].Snippet = %q, want snippet A", got)
	}
	if got := *trace.result.Sources[0].PublishedAt; got != "2026-09-01" {
		t.Errorf("Sources[0].PublishedAt = %q, want 2026-09-01", got)
	}
}

// TestE2E_DeepSeekProvider_MockTextOnly reproduces the user-reported
// error path. The mock returns a plain text completion with no tool
// use. The provider MUST surface CodeProviderError with the documented
// "no web_search_tool_result blocks" message.
func TestE2E_DeepSeekProvider_MockTextOnly(t *testing.T) {
	handler := captureHandler(200, `{
		"id": "msg_test_no_tools",
		"type": "message",
		"role": "assistant",
		"content": [
			{"type": "text", "text": "I'm sorry, I cannot perform web searches."}
		],
		"model": "deepseek-v4-flash",
		"stop_reason": "end_turn",
		"usage": {"input_tokens": 50, "output_tokens": 20}
	}`)
	trace := runOneSearch(t, handler, func(*searchdeepseek.Options) {})
	dumpRequest(t, trace)
	dumpResult(t, trace)
	if trace.err == nil {
		t.Fatalf("expected CodeProviderError, got success")
	}
	we, ok := trace.err.(*web.WebError)
	if !ok {
		t.Fatalf("expected *web.WebError, got %T: %v", trace.err, trace.err)
	}
	if we.Code != web.CodeProviderError {
		t.Errorf("code = %q, want %q", we.Code, web.CodeProviderError)
	}
	if !strings.Contains(we.Message, "web_search_tool_result") {
		t.Errorf("message missing 'web_search_tool_result'; got: %s", we.Message)
	}
}

// TestE2E_DeepSeekProvider_MockAuthError covers the 4xx path. The
// provider must surface the error envelope's message rather than the
// generic HTTP status line.
func TestE2E_DeepSeekProvider_MockAuthError(t *testing.T) {
	handler := captureHandler(401, `{
		"type": "error",
		"error": {
			"type": "authentication_error",
			"message": "Authentication Fails, Your api key: **** is invalid"
		}
	}`)
	trace := runOneSearch(t, handler, func(o *searchdeepseek.Options) { o.APIKey = "bad-key" })
	dumpRequest(t, trace)
	dumpResult(t, trace)
	if trace.err == nil {
		t.Fatalf("expected auth error, got success")
	}
	we, ok := trace.err.(*web.WebError)
	if !ok {
		t.Fatalf("expected *web.WebError, got %T: %v", trace.err, trace.err)
	}
	if we.Code != web.CodeProviderError {
		t.Errorf("code = %q, want %q", we.Code, web.CodeProviderError)
	}
	if !strings.Contains(we.Message, "Authentication Fails") {
		t.Errorf("message missing 'Authentication Fails'; got: %s", we.Message)
	}
}

// resultAsPtr avoids copying the result struct on every test path; the
// trace is per-test so the alias is safe.
func resultAsPtr(r web.WebSearchResult) *web.WebSearchResult {
	rCopy := r
	return &rCopy
}
