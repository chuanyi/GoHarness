package piai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/llm/llm"
	"go-harness/llm/llm-retry"
)

func newAdapter(t *testing.T, profile map[string]any, resolve func(string) (string, bool)) *adapter {
	t.Helper()
	rc, err := parseRoute("r1", profile)
	if err != nil {
		t.Fatalf("parseRoute: %v", err)
	}
	if resolve == nil {
		resolve = func(string) (string, bool) { return "", false }
	}
	return &adapter{cfg: rc, client: http.DefaultClient, resolveKey: resolve}
}

func TestParseRouteRequiresBaseURL(t *testing.T) {
	if _, err := parseRoute("r", map[string]any{"apiKeyEnv": "X"}); err == nil {
		t.Fatal("baseURL should be required")
	}
}

func TestParseRouteRejectsUnsupportedApi(t *testing.T) {
	// Truly unsupported protocols (e.g. Google Gemini, Bedrock) must be
	// rejected at registration so a bad settings edit doesn't silently
	// take the route live with a dead adapter.
	_, err := parseRoute("r", map[string]any{"baseURL": "http://x", "api": "gemini"})
	if err == nil || !strings.Contains(err.Error(), "unsupported api") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRouteAcceptsThreeProtocols(t *testing.T) {
	cases := []struct {
		api string
	}{
		{api: ""},
		{api: "openai"},
		{api: "openai-completions"},
		{api: "openai-chat"},
		{api: "openai-responses"},
		{api: "anthropic-messages"},
	}
	for _, c := range cases {
		t.Run(c.api, func(t *testing.T) {
			profile := map[string]any{"baseURL": "http://x"}
			if c.api != "" {
				profile["api"] = c.api
			}
			rc, err := parseRoute("r", profile)
			if err != nil {
				t.Fatalf("api=%q err=%v", c.api, err)
			}
			if rc.api != c.api {
				t.Fatalf("api=%q stored=%q", c.api, rc.api)
			}
		})
	}
}

func TestParseRouteModelsAndDefaults(t *testing.T) {
	rc, err := parseRoute("openai", map[string]any{
		"baseURL":              "https://api.openai.com/v1/",
		"apiKeyEnv":            "OPENAI_API_KEY",
		"displayName":          "OpenAI",
		"reasoning":            "high",
		"defaultContextWindow": 128000,
		"models": []any{
			map[string]any{"id": "gpt-5", "name": "GPT-5", "contextWindow": 400000, "maxTokens": 64000,
				"reasoningEfforts": map[string]any{"minimal": "", "high": "High"}},
			map[string]any{"id": "o4-mini"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.baseURL != "https://api.openai.com/v1" { // trailing slash trimmed
		t.Fatalf("baseURL = %q", rc.baseURL)
	}
	if rc.displayName != "OpenAI" || rc.defaultReasoning != "high" || rc.defaultContextWindow != 128000 {
		t.Fatalf("route = %+v", rc)
	}
	if len(rc.models) != 2 || rc.models[0].id != "gpt-5" || rc.models[0].contextWindow != 400000 {
		t.Fatalf("models = %+v", rc.models)
	}
	if rc.models[1].name != "o4-mini" { // name defaults to id
		t.Fatalf("model 2 = %+v", rc.models[1])
	}
	if len(rc.models[0].efforts) != 2 {
		t.Fatalf("efforts = %+v", rc.models[0].efforts)
	}
}

func TestAdapterMissingCredential(t *testing.T) {
	a := newAdapter(t, map[string]any{"baseURL": "http://127.0.0.1:1", "apiKeyEnv": "NOPE"}, nil)
	err := a.Stream(context.Background(), llm.GenerateOptions{Model: "m"}, func(llm.StreamChunk) error { return nil })
	le, ok := llm.AsLlmError(err)
	if !ok || le.Failure.Code != llm.CodeMissingCredential {
		t.Fatalf("err = %v; want MISSING_CREDENTIAL", err)
	}
}

func TestAdapterStreamsWithResolvedKey(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newAdapter(t, map[string]any{"baseURL": srv.URL, "apiKeyEnv": "OPENAI_API_KEY"},
		func(env string) (string, bool) { return "sk-live", env == "OPENAI_API_KEY" })

	var chunks []llm.StreamChunk
	err := a.Stream(context.Background(), llm.GenerateOptions{Model: "gpt-5", Messages: []llm.Message{llm.NewUserMessage("hi")}},
		func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if gotAuth != "Bearer sk-live" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if chunks[len(chunks)-1].Reason != llm.FinishStop {
		t.Fatalf("terminal = %+v", chunks[len(chunks)-1])
	}
}

func TestAdapterKeylessRouteSendsNoBearer(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newAdapter(t, map[string]any{"baseURL": srv.URL}, nil) // no apiKeyEnv
	if err := a.Stream(context.Background(), llm.GenerateOptions{Model: "local"}, func(llm.StreamChunk) error { return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	// Anonymous services must receive no Authorization header.
	if gotAuth != "" {
		t.Fatalf("keyless route auth = %q", gotAuth)
	}
}

func TestCatalogSeam(t *testing.T) {
	a := newAdapter(t, map[string]any{
		"baseURL": "http://x", "displayName": "Acme", "reasoning": "medium",
		"models": []any{map[string]any{"id": "acme-1", "name": "Acme One", "contextWindow": 32000}},
	}, nil)

	if info := a.ProviderInfo("acme"); info.ID != "acme" || info.Name != "Acme" {
		t.Fatalf("ProviderInfo = %+v", info)
	}
	models, _ := a.ListModels(context.Background(), "acme")
	if len(models) != 1 || models[0].ID != "acme-1" || models[0].Name != "Acme One" {
		t.Fatalf("ListModels = %+v", models)
	}
	known, _ := a.ResolveModel(context.Background(), "acme", "acme-1")
	if known.Name != "Acme One" || known.Context.ContextWindow != 32000 {
		t.Fatalf("ResolveModel known = %+v", known)
	}
	unknown, _ := a.ResolveModel(context.Background(), "acme", "acme-private")
	if unknown.Name != "acme-private" || unknown.Context.ContextWindow != defaultContextWindow {
		t.Fatalf("ResolveModel unknown = %+v", unknown)
	}
	if unknown.Reasoning == nil || unknown.Reasoning.DefaultEffort != "medium" {
		t.Fatalf("route default reasoning not applied: %+v", unknown.Reasoning)
	}
}

func TestPluginRegistersConfigRoutesOnRuntime(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(llm.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	rt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")

	if _, err := ctx.Plugin(Plugin(), map[string]any{
		"providers": map[string]any{
			"groq": map[string]any{
				"baseURL":   "https://api.groq.com/openai/v1",
				"apiKeyEnv": "GROQ_API_KEY",
				"models":    []any{map[string]any{"id": "llama-4", "name": "Llama 4"}},
			},
		},
	}); err != nil {
		t.Fatalf("mount pi-ai: %v", err)
	}

	if _, ok := rt.Resolve("groq"); !ok {
		t.Fatalf("route 'groq' not registered; providers = %v", rt.ProviderIDs())
	}
	models, err := rt.ListModels(context.Background(), "groq")
	if err != nil || len(models) != 1 || models[0].ID != "llama-4" {
		t.Fatalf("ListModels(groq) = %+v, %v", models, err)
	}
	infos := rt.ListProviders()
	found := false
	for _, i := range infos {
		if i.ID == "groq" {
			found = true
		}
	}
	if !found {
		t.Fatalf("groq missing from ListProviders: %+v", infos)
	}
}

func TestPiaiSettingsSchemaIncludesApiUnion(t *testing.T) {
	// The frontend's protocolChoices walks
	// schema.nodeAtPath(rehydrate, ['providers', PROBE_ROUTE, 'api']); the
	// result must be a union whose every entry the port actually supports.
	//
	// go-harness now speaks three protocols: openai-completions (the
	// original chat/completions), openai-responses (/v1/responses), and
	// anthropic-messages (/v1/messages). The frontend uses this union to
	// populate the "add custom provider" protocol picker, so the wire
	// shape must advertise exactly the protocols parseRoute accepts.
	//
	// schemastery wire contract: list entries are uids (pointers into refs)
	// not inline objects — getRef would resolve inline objects to
	// undefined. Each protocol is its own numbered const ref.
	sch := piaiSettingsSchema()
	refs, ok := sch["refs"].(map[string]any)
	if !ok {
		t.Fatalf("schema.refs missing or not an object: %v", sch["refs"])
	}
	apiUnion, ok := refs["3"].(map[string]any)
	if !ok {
		t.Fatalf("refs[3] (api union) missing or not an object: %v", refs["3"])
	}
	if apiUnion["type"] != "union" {
		t.Fatalf("api union type = %v, want union", apiUnion["type"])
	}
	list, ok := apiUnion["list"].([]any)
	if !ok {
		t.Fatalf("api union list missing or not a slice: %v", apiUnion["list"])
	}
	want := []string{"openai-completions", "openai-responses", "anthropic-messages"}
	if len(list) != len(want) {
		t.Fatalf("api union length = %d, want %d (entries: %v)", len(list), len(want), list)
	}
	for i, w := range want {
		uid, ok := list[i].(int)
		if !ok {
			t.Fatalf("api union[%d] not a uid (int): %v", i, list[i])
		}
		uidStr := fmt.Sprintf("%d", uid)
		entry, ok := refs[uidStr].(map[string]any)
		if !ok {
			t.Fatalf("refs[%s] (const entry) missing or not an object", uidStr)
		}
		if entry["type"] != "const" || entry["value"] != w {
			t.Fatalf("const[%d] (uid %s) = %v, want const %q", i, uidStr, entry, w)
		}
	}
}

func TestValidatePiaiSettings(t *testing.T) {
	cases := []struct {
		name    string
		value   map[string]any
		wantErr string
	}{
		{name: "nil", value: nil, wantErr: ""},
		{name: "no providers", value: map[string]any{}, wantErr: ""},
		{name: "valid profile", value: map[string]any{
			"providers": map[string]any{
				"openai": map[string]any{"baseURL": "https://api.openai.com/v1"},
			},
		}, wantErr: ""},
		{name: "missing baseURL", value: map[string]any{
			"providers": map[string]any{
				"openai": map[string]any{"displayName": "OpenAI"},
			},
		}, wantErr: "providers.openai.baseURL is required"},
		{name: "providers not dict", value: map[string]any{
			"providers": []any{"openai"},
		}, wantErr: "providers must be a dict"},
		{name: "profile not object", value: map[string]any{
			"providers": map[string]any{"openai": "not-object"},
		}, wantErr: "providers.openai must be an object"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validatePiaiSettings(c.value)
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

// --- pi-ai v0.1.6 parity tests --------------------------------------------

func TestParseRouteRetryPolicyNormal(t *testing.T) {
	rc, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"retryPolicy": map[string]any{
			"mode": "normal", "maxRetries": 3, "retryableCodes": []any{"RATE_LIMIT", "SERVER"},
			"initialDelayMs": 500, "maxDelayMs": 30000, "jitterRatio": 0.2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.retryPolicy == nil {
		t.Fatal("retryPolicy not stored")
	}
	if rc.retryPolicy.Mode != llmretry.ModeNormal || rc.retryPolicy.MaxRetries != 3 {
		t.Fatalf("mode/maxRetries = %+v", rc.retryPolicy)
	}
	if len(rc.retryPolicy.RetryableCodes) != 2 {
		t.Fatalf("retryableCodes = %v", rc.retryPolicy.RetryableCodes)
	}
	if rc.retryPolicy.JitterRatio != 0.2 {
		t.Fatalf("jitterRatio = %v", rc.retryPolicy.JitterRatio)
	}
}

func TestParseRouteRetryPolicyRejectsBadMode(t *testing.T) {
	if _, err := parseRoute("r", map[string]any{
		"baseURL":     "http://x",
		"retryPolicy": map[string]any{"mode": "infinite"},
	}); err == nil || !strings.Contains(err.Error(), "always|normal") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRouteCompatFull(t *testing.T) {
	rc, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"compat": map[string]any{
			"thinkingFormat": "deepseek",
			"maxTokensField": "max_completion_tokens",
			"requiresReasoningContentOnAssistantMessages": true,
			"forceAdaptiveThinking":                       true,
			"supportsTemperature":                         false,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.compat.ThinkingFormatStr != "deepseek" || rc.compat.MaxTokensFieldStr != "max_completion_tokens" {
		t.Fatalf("compat = %+v", rc.compat)
	}
	if !rc.compat.RequiresReasoningContentOnAssistantMsgs {
		t.Fatal("RequiresReasoningContentOnAssistantMsgs lost")
	}
	if !rc.compat.ForceAdaptiveThinking || rc.compat.SupportsTemperature {
		t.Fatalf("anthropic bool = %+v", rc.compat)
	}
}

func TestParseRouteCompatRejectsUnknownField(t *testing.T) {
	if _, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"compat":  map[string]any{"forceOpenAIStream": true},
	}); err == nil || !strings.Contains(err.Error(), "not a configurable compat field") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRouteHeadersBasicPass(t *testing.T) {
	rc, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"headers": map[string]any{"X-Custom": "v1", "Authorization": "Bearer something"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.headers["X-Custom"] != "v1" {
		t.Fatalf("headers = %+v", rc.headers)
	}
}

func TestParseRouteHeadersRejectsInvalidValue(t *testing.T) {
	if _, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"headers": map[string]any{"Bad": "v\r\nInjected: yes"},
	}); err == nil || !strings.Contains(err.Error(), "not a valid HTTP header") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRouteThinkingBudgets(t *testing.T) {
	rc, err := parseRoute("r", map[string]any{
		"baseURL":         "http://x",
		"thinkingBudgets": map[string]any{"minimal": 100, "low": 500, "medium": 1000, "high": 4000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.thinkingBudgets.Minimal != 100 || rc.thinkingBudgets.High != 4000 {
		t.Fatalf("thinkingBudgets = %+v", rc.thinkingBudgets)
	}
}

func TestParseRouteCacheRetentionValid(t *testing.T) {
	for _, v := range []string{"none", "short", "long"} {
		rc, err := parseRoute("r", map[string]any{"baseURL": "http://x", "cacheRetention": v})
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if rc.cacheRetention != v {
			t.Fatalf("cacheRetention = %q", rc.cacheRetention)
		}
	}
}

func TestParseRouteCacheRetentionRejects(t *testing.T) {
	if _, err := parseRoute("r", map[string]any{"baseURL": "http://x", "cacheRetention": "forever"}); err == nil {
		t.Fatal("expected reject")
	}
}

func TestParseRouteTransportValid(t *testing.T) {
	for _, v := range []string{"sse", "websocket", "websocket-cached", "auto"} {
		if _, err := parseRoute("r", map[string]any{"baseURL": "http://x", "transport": v}); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
	}
}

func TestParseRouteModelOverridesNoIdField(t *testing.T) {
	rc, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"modelOverrides": map[string]any{
			"gpt-5": map[string]any{
				"id":     "gpt-5", // forbidden — id is the dict key
				"compat": map[string]any{"forceAdaptiveThinking": true},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "is the dict key") {
		t.Fatalf("err = %v", err)
	}
	_ = rc
}

func TestParseRouteModelOverridesAccepted(t *testing.T) {
	rc, err := parseRoute("r", map[string]any{
		"baseURL": "http://x",
		"modelOverrides": map[string]any{
			"gpt-5": map[string]any{
				"compat": map[string]any{"forceAdaptiveThinking": true},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.modelOverrides["gpt-5"] == nil || !rc.modelOverrides["gpt-5"].ForceAdaptiveThinking {
		t.Fatalf("modelOverrides = %+v", rc.modelOverrides)
	}
}

func TestValidatePiaiSettingsNumericTypes(t *testing.T) {
	// CLAUDE.md §4: float64 + int + int64 must all pass (settings
	// writes via encoding/json produce float64; yaml.v3 Load produces
	// int). Cold-load + write path each run Validate.
	cases := []map[string]any{
		{"providers": map[string]any{"x": map[string]any{"baseURL": "http://x", "defaultContextWindow": 100000}}},
		{"providers": map[string]any{"x": map[string]any{"baseURL": "http://x", "defaultContextWindow": float64(100000)}}},
		{"providers": map[string]any{"x": map[string]any{"baseURL": "http://x", "defaultContextWindow": int64(100000)}}},
	}
	for i, v := range cases {
		if err := validatePiaiSettings(v); err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
	}
}

func TestValidatePiaiSettingsCompatUnknownField(t *testing.T) {
	v := map[string]any{
		"providers": map[string]any{
			"x": map[string]any{"baseURL": "http://x", "compat": map[string]any{"openaiStream": true}},
		},
	}
	if err := validatePiaiSettings(v); err == nil {
		t.Fatal("expected reject")
	}
}

func TestValidatePiaiSettingsRetryPolicyBadCodes(t *testing.T) {
	v := map[string]any{
		"providers": map[string]any{
			"x": map[string]any{
				"baseURL":     "http://x",
				"retryPolicy": map[string]any{"retryableCodes": []any{"OK", 42}},
			},
		},
	}
	if err := validatePiaiSettings(v); err == nil {
		t.Fatal("expected reject")
	}
}

func TestPiaiSettingsSchemaIncludesRetryPolicy(t *testing.T) {
	schema := piaiSettingsSchema()
	refs, ok := schema["refs"].(map[string]any)
	if !ok {
		t.Fatal("refs missing")
	}
	// 12: retryPolicy object; 13: mode union; 14: retryableCodes; 15:
	// jitterRatio; 16/17: mode consts.
	for _, ref := range []string{"12", "13", "14", "15", "16", "17"} {
		if _, ok := refs[ref]; !ok {
			t.Fatalf("ref %s missing from schema", ref)
		}
	}
}

func TestPiaiSettingsSchemaIncludesCompat(t *testing.T) {
	schema := piaiSettingsSchema()
	refs := schema["refs"].(map[string]any)
	for _, ref := range []string{"18", "19"} {
		if _, ok := refs[ref]; !ok {
			t.Fatalf("ref %s missing", ref)
		}
	}
}

func TestPiaiSettingsSchemaProtocolChoicesStable(t *testing.T) {
	// The frontend's protocolChoices reads the union of refs 9/10/11;
	// any change there breaks FE decode (CLAUDE.md §2 wire shape rule).
	schema := piaiSettingsSchema()
	refs := schema["refs"].(map[string]any)
	for i, ref := range []string{"9", "10", "11"} {
		m, ok := refs[ref].(map[string]any)
		if !ok || m["type"] != "const" {
			t.Fatalf("ref %s missing or not const: %v", ref, m)
		}
		wantValues := []string{"openai-completions", "openai-responses", "anthropic-messages"}
		if m["value"] != wantValues[i] {
			t.Fatalf("ref %s value = %v, want %q", ref, m["value"], wantValues[i])
		}
	}
}

func TestAdapterPassesHeadersToOpenAICompat(t *testing.T) {
	// End-to-end: route's headers appear on the outgoing HTTP request.
	var gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCustom = r.Header.Get("X-Custom")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	a := newAdapter(t, map[string]any{
		"baseURL": srv.URL, "apiKeyEnv": "",
		"headers": map[string]any{"X-Custom": "trace-1"},
	}, nil)
	err := a.Stream(context.Background(), llm.GenerateOptions{Model: "m"},
		func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if gotCustom != "trace-1" {
		t.Fatalf("X-Custom = %q", gotCustom)
	}
}

func TestAdapterRoutesCompatToOpenAICompat(t *testing.T) {
	// End-to-end: route's compat.thinkingFormat="deepseek" omits
	// reasoning_effort from the wire body.
	var bodyText strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		bodyText.Write(buf)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	a := newAdapter(t, map[string]any{
		"baseURL": srv.URL, "apiKeyEnv": "",
		"defaultReasoning": "high",
		"compat":           map[string]any{"thinkingFormat": "deepseek"},
	}, nil)
	err := a.Stream(context.Background(), llm.GenerateOptions{Model: "m"},
		func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	body := bodyText.String()
	if strings.Contains(body, `"reasoning_effort"`) {
		t.Fatalf("reasoning_effort leaked onto wire when thinkingFormat=deepseek: %s", body)
	}
}

func TestInteractiveFreeDefault(t *testing.T) {
	for _, tc := range []struct {
		name                string
		models              any
		configured, allowed bool
	}{
		{"omitted", nil, true, true}, {"historical", nil, false, false}, {"empty", []any{}, true, false},
		{"listed", []any{map[string]any{"id": "free"}}, false, true}, {"removed", []any{map[string]any{"id": "other"}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := map[string]any{"baseURL": "http://127.0.0.1:1/v1"}
			if tc.models != nil {
				cfg["models"] = tc.models
			}
			ctx := cordis.New()
			defer ctx.Dispose()
			rt := llm.NewRuntime(ctx)
			if _, err := rt.RegisterAdapter([]string{"r1"}, newAdapter(t, cfg, nil)); err != nil {
				t.Fatal(err)
			}
			if err := rt.CheckInteractiveModel(context.Background(), "r1", "free", tc.configured); (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v err=%v", tc.allowed, err)
			}
		})
	}
}
