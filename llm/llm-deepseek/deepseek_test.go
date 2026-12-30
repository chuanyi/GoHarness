package deepseek

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

func TestDeepseekSettingsSchemaValid(t *testing.T) {
	// Mirrors the runtime front-end decoder: rehydrate must not throw.
	// The shape lives in vendored schemastery at runtime; here we just
	// assert the schema is non-empty and has a typed root.
	sch := deepseekSettingsSchema()
	if sch["uid"] != 1 {
		t.Fatalf("uid = %v, want 1", sch["uid"])
	}
	refs, ok := sch["refs"].(map[string]any)
	if !ok {
		t.Fatalf("schema.refs missing or not an object: %v", sch["refs"])
	}
	root, ok := refs["1"].(map[string]any)
	if !ok {
		t.Fatalf("refs[1] missing or not an object: %v", refs["1"])
	}
	if root["type"] != "object" {
		t.Fatalf("root type = %v, want object", root["type"])
	}
	if dict, ok := root["dict"].(map[string]any); !ok {
		t.Fatalf("root.dict missing or not an object: %v", root["dict"])
	} else {
		for _, k := range []string{"apiKeyEnv", "baseURL", "thinking", "reasoningEffort", "maxTokens", "models"} {
			if _, ok := dict[k]; !ok {
				t.Fatalf("root.dict missing field %q", k)
			}
		}
	}
}

func TestValidateDeepseekSettings(t *testing.T) {
	cases := []struct {
		name    string
		value   map[string]any
		wantErr string
	}{
		{name: "nil", value: nil, wantErr: ""},
		{name: "empty", value: map[string]any{}, wantErr: ""},
		{name: "all-valid-string", value: map[string]any{"apiKeyEnv": "X", "baseURL": "http://x"}, wantErr: ""},
		{name: "apiKeyEnv not string", value: map[string]any{"apiKeyEnv": 42}, wantErr: "apiKeyEnv must be a string"},
		{name: "baseURL not string", value: map[string]any{"baseURL": 99}, wantErr: "baseURL must be a string"},
		{name: "thinking invalid enum", value: map[string]any{"thinking": "sometimes"}, wantErr: "thinking must be"},
		{name: "maxTokens float64 ok", value: map[string]any{"maxTokens": float64(256000)}, wantErr: ""},
		{name: "maxTokens int ok", value: map[string]any{"maxTokens": 256000}, wantErr: ""},
		{name: "maxTokens negative", value: map[string]any{"maxTokens": -1.0}, wantErr: "maxTokens must be a positive integer"},
		{name: "maxTokens non-int float", value: map[string]any{"maxTokens": 1.5}, wantErr: "maxTokens must be a positive integer"},
		{name: "models not array", value: map[string]any{"models": "x"}, wantErr: "models must be an array"},
		{name: "model entry missing id", value: map[string]any{"models": []any{map[string]any{"name": "no-id"}}}, wantErr: "models[0].id must be"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateDeepseekSettings(c.value)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected err containing %q, got nil", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v; want substring %q", err, c.wantErr)
			}
		})
	}
}

func testConfig(baseURL string) Config {
	return Config{
		APIKeyEnv:       "GOHARNESS_TEST_DEEPSEEK_KEY",
		BaseURL:         baseURL,
		ReasoningEffort: "off",
		MaxTokens:       DefaultMaxTokens,
	}
}

// The message/tool/stream mapping and the happy-path SSE translation are
// covered in llm/openaicompat; these tests pin the deepseek wrapper's
// credential resolution and HTTP error classification.

func TestStreamAuthError(t *testing.T) {
	t.Setenv("GOHARNESS_TEST_DEEPSEEK_KEY", "sk-test")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid key"}}`))
	}))
	defer srv.Close()

	adapter := NewAdapter(testConfig(srv.URL), nil)
	err := adapter.Stream(context.Background(), llm.GenerateOptions{Provider: Provider, Model: "m"}, func(llm.StreamChunk) error { return nil })
	le, ok := llm.AsLlmError(err)
	if !ok || le.Failure.Code != llm.CodeAuth || le.Failure.Status != 401 {
		t.Fatalf("err = %v, want AUTH LlmError", err)
	}
}

func TestStreamRateLimitRetryAfter(t *testing.T) {
	t.Setenv("GOHARNESS_TEST_DEEPSEEK_KEY", "sk-test")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2.5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	defer srv.Close()

	adapter := NewAdapter(testConfig(srv.URL), nil)
	err := adapter.Stream(context.Background(), llm.GenerateOptions{Provider: Provider, Model: "m"}, func(llm.StreamChunk) error { return nil })
	le, ok := llm.AsLlmError(err)
	if !ok || le.Failure.Code != llm.CodeRateLimit || le.Failure.ProviderRetryAfterMs != 2500 {
		t.Fatalf("err = %v, want RATE_LIMIT with retry-after 2500ms", err)
	}
}

func TestStreamMissingCredential(t *testing.T) {
	// No env var set: the adapter must fail before any request with
	// MISSING_CREDENTIAL (dsh behavior).
	adapter := NewAdapter(testConfig("http://127.0.0.1:1"), nil)
	err := adapter.Stream(context.Background(), llm.GenerateOptions{Provider: Provider, Model: "m"}, func(llm.StreamChunk) error { return nil })
	le, ok := llm.AsLlmError(err)
	if !ok || le.Failure.Code != llm.CodeMissingCredential {
		t.Fatalf("err = %v, want MISSING_CREDENTIAL", err)
	}
}

// 出网校验：DeepSeek 有真正的关推理 variant，所以 harness 的 "off" 哨兵
// 在这条路由上落成显式的 "none"，而不是省略字段（省略等于沿用服务端
// 默认，对选了 Off 的用户来说是反的）。
func TestStreamMapsOffEffortToNone(t *testing.T) {
	t.Setenv("GOHARNESS_TEST_DEEPSEEK_KEY", "sk-test")
	cases := []struct {
		name            string
		option, deflt   string
		wantEffort      string
		wantFieldAbsent bool
	}{
		{name: "per-request off", option: "off", deflt: "high", wantEffort: EffortNone},
		{name: "configured default off", option: "", deflt: "off", wantEffort: EffortNone},
		{name: "explicit none passes through", option: "none", deflt: "high", wantEffort: EffortNone},
		{name: "ladder id passes through", option: "xhigh", deflt: "high", wantEffort: "xhigh"},
		{name: "default applies when unset", option: "", deflt: "high", wantEffort: "high"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer srv.Close()
			cfg := testConfig(srv.URL)
			cfg.ReasoningEffort = c.deflt
			adapter := NewAdapter(cfg, nil)
			err := adapter.Stream(context.Background(), llm.GenerateOptions{
				Provider: Provider, Model: "m", ReasoningEffort: c.option,
			}, func(llm.StreamChunk) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			got, present := body["reasoning_effort"]
			if c.wantFieldAbsent {
				if present {
					t.Fatalf("reasoning_effort must be omitted, got %#v", got)
				}
				return
			}
			if got != c.wantEffort {
				t.Fatalf("reasoning_effort = %#v, want %q", got, c.wantEffort)
			}
			// 无论如何，端点拒收的 "off" 绝不能出网。
			if got == "off" {
				t.Fatal(`the endpoint rejects "off"; it must never reach the wire`)
			}
		})
	}
}
