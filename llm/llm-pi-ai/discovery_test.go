package piai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

func TestDiscoverModels_OpenAIListing(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("authorization"), r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"id":"m1","context_length":128000,"top_provider":{"max_completion_tokens":8192}},{"id":"m2","display_name":"Model Two"},{"name":"no-id"}]}`))
	}))
	defer srv.Close()
	// A typed key wins over the stored credential.
	stored := &storedDiscoveryProfile{baseURL: srv.URL + "/v1/", apiKey: func() (string, bool) { return "stored", true }}
	models, err := discoverModels(context.Background(), srv.Client(), llm.ModelDiscoveryRequest{Provider: "p", APIKey: "typed"}, stored)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer typed" || gotPath != "/v1/models" {
		t.Fatalf("request auth=%q path=%q", gotAuth, gotPath)
	}
	if len(models) != 2 || models[0].ID != "m1" || models[0].Name != "m1" || models[0].ContextWindow != 128000 || models[0].MaxTokens != 8192 ||
		models[1].Name != "Model Two" {
		t.Fatalf("models = %+v", models)
	}
}

func TestDiscoverModels_AnthropicAndKeyedListing(t *testing.T) {
	var gotKey, gotVersion, gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotVersion, gotURL = r.Header.Get("x-api-key"), r.Header.Get("anthropic-version"), r.URL.String()
		_, _ = w.Write([]byte(`{"models":{"b":{"name":"B"},"a":{"limit":{"context":1000,"output":10}}}}`))
	}))
	defer srv.Close()
	stored := &storedDiscoveryProfile{api: "anthropic-messages", apiKey: func() (string, bool) { return "sk", true }}
	models, err := discoverModels(context.Background(), srv.Client(), llm.ModelDiscoveryRequest{Provider: "p", BaseURL: srv.URL + "/v1"}, stored)
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "sk" || gotVersion != anthropicVersion || gotURL != "/v1/models?limit=1000" {
		t.Fatalf("anthropic request key=%q version=%q url=%q", gotKey, gotVersion, gotURL)
	}
	if len(models) != 2 || models[0].ID != "a" || models[0].ContextWindow != 1000 || models[1].Name != "B" {
		t.Fatalf("models = %+v (want keyed listing sorted a, b)", models)
	}
}

func TestDiscoverModels_Failures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer srv.Close()
	ctx := context.Background()
	if _, err := discoverModels(ctx, srv.Client(), llm.ModelDiscoveryRequest{BaseURL: srv.URL}, nil); err == nil || !strings.Contains(err.Error(), "check the API key") {
		t.Fatalf("401 err = %v", err)
	}
	if _, err := discoverModels(ctx, srv.Client(), llm.ModelDiscoveryRequest{Provider: "p"}, nil); err == nil || !strings.Contains(err.Error(), "set a baseURL") {
		t.Fatalf("no baseURL err = %v", err)
	}
	if _, err := discoverModels(ctx, srv.Client(), llm.ModelDiscoveryRequest{BaseURL: srv.URL, API: "google"}, nil); err == nil || !strings.Contains(err.Error(), "no model listing") {
		t.Fatalf("unlisted protocol err = %v", err)
	}
	if _, err := discoverModels(ctx, srv.Client(), llm.ModelDiscoveryRequest{BaseURL: srv.URL, APIKey: "a\nb"}, nil); err == nil || !strings.Contains(err.Error(), "HTTP header") {
		t.Fatalf("bad key err = %v", err)
	}
}
