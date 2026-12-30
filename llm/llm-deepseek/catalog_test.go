package deepseek

import (
	"context"
	"testing"

	"go-harness/llm/llm"
)

func TestProviderInfo(t *testing.T) {
	a := NewAdapter(Config{MaxTokens: DefaultMaxTokens}, nil)
	if info := a.ProviderInfo(Provider); info.ID != Provider || info.Name != "DeepSeek" {
		t.Fatalf("ProviderInfo: %+v", info)
	}
}

func TestListModelsDefaultAndOverride(t *testing.T) {
	def := NewAdapter(Config{}, nil)
	got, err := def.ListModels(context.Background(), Provider)
	if err != nil || len(got) != len(defaultModels) {
		t.Fatalf("default catalog: %+v, %v", got, err)
	}
	if got[0].ID != "deepseek-flash" {
		t.Errorf("first default model (V41 Flash): %+v", got[0])
	}

	custom := NewAdapter(Config{Models: []llm.ModelInfo{{Provider: Provider, ID: "x", Name: "X"}}}, nil)
	got, _ = custom.ListModels(context.Background(), Provider)
	if len(got) != 1 || got[0].ID != "x" {
		t.Fatalf("custom catalog: %+v", got)
	}

	// An explicit empty list disables discovery.
	none := NewAdapter(Config{Models: []llm.ModelInfo{}}, nil)
	got, _ = none.ListModels(context.Background(), Provider)
	if len(got) != 0 {
		t.Fatalf("empty catalog should disable discovery: %+v", got)
	}
}

func TestResolveModelKnownAndUnknown(t *testing.T) {
	a := NewAdapter(Config{MaxTokens: DefaultMaxTokens}, nil)

	known, err := a.ResolveModel(context.Background(), Provider, "deepseek-v4-pro")
	if err != nil || known.Name != "DeepSeek-V4-Pro" {
		t.Fatalf("known model: %+v, %v", known, err)
	}
	if known.Reasoning == nil || known.Reasoning.DefaultEffort != DefaultReasoningEffort {
		t.Fatalf("reasoning ladder: %+v", known.Reasoning)
	}
	if known.Context == nil || known.Context.ContextWindow != DefaultContextWindow {
		t.Fatalf("context: %+v", known.Context)
	}

	// The route forwards arbitrary ids — an unlisted model still resolves.
	unknown, err := a.ResolveModel(context.Background(), Provider, "deepseek-private-endpoint-model")
	if err != nil || unknown.ID != "deepseek-private-endpoint-model" || unknown.Name != "deepseek-private-endpoint-model" {
		t.Fatalf("unknown model: %+v, %v", unknown, err)
	}
}

func TestCredentialResolverOverridesEnv(t *testing.T) {
	// resolveKey wins; a nil env is irrelevant when the resolver supplies one.
	a := NewAdapter(testConfig("http://127.0.0.1:1"), func(env string) (string, bool) {
		if env == "GOHARNESS_TEST_DEEPSEEK_KEY" {
			return "sk-from-resolver", true
		}
		return "", false
	})
	// The request will fail to connect, but only AFTER the credential check
	// passes — so a MISSING_CREDENTIAL here would mean the resolver was ignored.
	err := a.Stream(context.Background(), llm.GenerateOptions{Provider: Provider, Model: "m"}, func(llm.StreamChunk) error { return nil })
	if le, ok := llm.AsLlmError(err); ok && le.Failure.Code == llm.CodeMissingCredential {
		t.Fatalf("resolver was ignored: %v", err)
	}
}

// 阶梯 id 必须是端点真正接受的那些。线上 DeepSeek 对未知 variant 直接 400：
//
//	reasoning_effort: unknown variant `off`, expected one of `none`,
//	`minimal`, `low`, `medium`, `high`, `xhigh`, `max`
//
// 早期 catalog 宣传的是 off|high|max，于是在模型选择器里选 "Off" 会让该
// 会话之后每一次请求都失败。
func TestReasoningLadderMatchesEndpointVariants(t *testing.T) {
	accepted := map[string]bool{
		"none": true, "minimal": true, "low": true,
		"medium": true, "high": true, "xhigh": true, "max": true,
	}
	a := NewAdapter(Config{MaxTokens: DefaultMaxTokens}, nil)
	resolved, err := a.ResolveModel(context.Background(), Provider, "deepseek-flash")
	if err != nil || resolved.Reasoning == nil {
		t.Fatalf("resolve: %+v, %v", resolved, err)
	}
	seen := map[string]bool{}
	for _, e := range resolved.Reasoning.Efforts {
		if !accepted[e.ID] {
			t.Fatalf("effort id %q is not an endpoint variant; the endpoint 400s on it", e.ID)
		}
		if e.Name == "" {
			t.Fatalf("effort %q has no display name", e.ID)
		}
		seen[e.ID] = true
	}
	// 关推理必须可选，且用端点认的 id。
	if !seen[EffortNone] {
		t.Fatalf("the ladder must offer %q: %+v", EffortNone, resolved.Reasoning.Efforts)
	}
	if !accepted[resolved.Reasoning.DefaultEffort] {
		t.Fatalf("default effort %q is not an endpoint variant", resolved.Reasoning.DefaultEffort)
	}
}

func TestNormalizeReasoningEffort(t *testing.T) {
	cases := map[string]string{
		"off":     EffortNone, // 旧 id：已记录在会话/设置里的，必须继续可用
		"none":    "none",
		"high":    "high",
		"xhigh":   "xhigh",
		"":        "",
		"future1": "future1", // 未知 id 透传，端点新增 variant 无需改适配器
	}
	for in, want := range cases {
		if got := normalizeReasoningEffort(in); got != want {
			t.Fatalf("normalizeReasoningEffort(%q) = %q, want %q", in, got, want)
		}
	}
}
