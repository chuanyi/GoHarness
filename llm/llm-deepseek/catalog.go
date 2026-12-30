package deepseek

import (
	"context"

	"go-harness/llm/llm"
)

// Advisory catalog for the deepseek-official route (dsh dsh-llm-deepseek
// catalog projection). The entries improve selector UX for known public
// models; every unlisted model id continues to pass through Stream unchanged.

// defaultModels is the shipped display catalog when config supplies no
// `models` list (dsh: deepseek-flash V41 Flash default, plus V4 Flash /
// V4 Pro retained, plus the image-capable V4 Flash Vision Exp preview).
// The entry order is the selector display order; deepseek-flash is the
// dsh default for Chat Completions since 0.1.5-rc.x.
var defaultModels = []llm.ModelInfo{
	{Provider: Provider, ID: "deepseek-flash", Name: "DeepSeek-V41-Flash", Description: "默认推荐模型,支持图像", InputModalities: []string{llm.ModalityText, llm.ModalityImage}},
	{Provider: Provider, ID: "deepseek-v4-flash", Name: "DeepSeek-V4-Flash", Description: "官方快速模型", InputModalities: []string{llm.ModalityText}},
	{Provider: Provider, ID: "deepseek-v4-pro", Name: "DeepSeek-V4-Pro", Description: "官方旗舰模型", InputModalities: []string{llm.ModalityText}},
	{Provider: Provider, ID: "deepseek-v4-flash-vision-exp", Name: "DeepSeek-V4-Flash-Vision-Exp", Description: "图像输入预览", InputModalities: []string{llm.ModalityText, llm.ModalityImage}},
}

// reasoningEfforts is the adapter-owned effort ladder for every deepseek
// model, matching the request-time reasoning_effort field. The ids are the
// endpoint's own accepted variants — it rejects anything else outright:
//
//	reasoning_effort: unknown variant `off`, expected one of `none`,
//	`minimal`, `low`, `medium`, `high`, `xhigh`, `max`
//
// "Off" is spelled `none` here for exactly that reason; the legacy `off` id
// that earlier builds advertised is normalized on the way out (see
// normalizeReasoningEffort) so sessions and settings that recorded it keep
// working instead of 400-ing on every request.
var reasoningEfforts = llm.ModelReasoningInfo{
	Efforts: []llm.ReasoningEffortInfo{
		{ID: EffortNone, Name: "Off", Description: "不进行推理"},
		{ID: "minimal", Name: "Minimal"},
		{ID: "low", Name: "Low"},
		{ID: "medium", Name: "Medium"},
		{ID: "high", Name: "High"},
		{ID: "xhigh", Name: "X-High"},
		{ID: "max", Name: "Max"},
	},
	DefaultEffort: DefaultReasoningEffort,
}

// ProviderInfo describes the deepseek-official route (dsh LlmAdapter.providerInfo).
func (a *Adapter) ProviderInfo(provider string) llm.ProviderInfo {
	return llm.ProviderInfo{ID: provider, Name: "DeepSeek"}
}

// ListModels returns the configured display catalog, or the shipped default
// when config named none. An explicit empty list disables discovery (dsh
// contract).
func (a *Adapter) ListModels(_ context.Context, _ string) ([]llm.ModelInfo, error) {
	if a.config.Models != nil {
		return append([]llm.ModelInfo(nil), a.config.Models...), nil
	}
	return append([]llm.ModelInfo(nil), defaultModels...), nil
}

// ResolveModel resolves exact-model metadata: context window, the adapter's
// output cap, and the reasoning ladder. Every model id is answered (the route
// forwards arbitrary ids); a listed model also carries its display name and
// description.
func (a *Adapter) ResolveModel(_ context.Context, provider, model string) (llm.ResolvedModelInfo, error) {
	efforts := reasoningEfforts
	resolved := llm.ResolvedModelInfo{
		ModelInfo:        llm.ModelInfo{Provider: provider, ID: model, Name: model},
		Context:          &llm.ModelContext{ContextWindow: DefaultContextWindow},
		DefaultMaxTokens: a.config.MaxTokens,
		Reasoning:        &efforts,
	}
	for _, m := range a.catalog() {
		if m.ID == model {
			resolved.Name = m.Name
			resolved.Description = m.Description
			resolved.InputModalities = m.InputModalities
			break
		}
	}
	return resolved, nil
}

// catalog is the effective display list (config or default).
func (a *Adapter) catalog() []llm.ModelInfo {
	if a.config.Models != nil {
		return a.config.Models
	}
	return defaultModels
}
