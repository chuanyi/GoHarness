package sessiontitle

// Config resolution (dsh session-title + session-title-first-prompt-llm
// merged config). Defaults match the dsh base bundle
// (packages/bundle/base/cordis.patch.yml).

import "fmt"

// Defaults (dsh cordis.patch.yml session-title / session-title-llm blocks).
const (
	defaultFallbackMaxWords    = 5
	defaultFallbackMaxBytes    = 40
	defaultTargetWords         = 5
	defaultTargetCjkCharacters = 10
	defaultMaxInputBytes       = 4096
	defaultMaxOutputTokens     = 64
	defaultTimeoutMs           = 60000
	// defaultReasoningEffort turns reasoning OFF for the title call.
	//
	// go-harness adaptation, not a dsh deviation of intent: llm-deepseek
	// defaults every request to reasoningEffort "high", and reasoning tokens
	// count against MaxTokens. A 64-token budget is then spent thinking and
	// the stream finishes with max-tokens before a single title character
	// arrives — every revision fails and every session keeps its fallback.
	// A one-line title has nothing to reason about, so this is both the fix
	// and the cheaper call.
	//
	// "off" is the harness-internal sentinel (openaicompat.EffortOff): the
	// deepseek adapter maps it to that endpoint's real "none" variant, and
	// every other OpenAI-compatible route omits the field. Portable either
	// way — never send a provider-specific id from here.
	defaultReasoningEffort = "off"
)

// Revision cadences (dsh SessionTitleAutomaticCadence).
const (
	// ModeFirstPrompt revises once, from the first human message of a root
	// session (the dsh base bundle's choice: one cheap call per session).
	ModeFirstPrompt = "first-prompt"
	// ModeAllPrompts re-revises on every eligible human message.
	ModeAllPrompts = "all-prompts"
)

// LlmConfig configures the optional model revision.
type LlmConfig struct {
	Auto                bool
	Mode                string
	TargetWords         int
	TargetCjkCharacters int
	MaxInputBytes       int
	MaxOutputTokens     int
	TimeoutMs           int
	// ReasoningEffort is the adapter-owned effort id passed with the call
	// ("off" by default; adapters that do not know it ignore it).
	ReasoningEffort string
	// Provider/Model force one route; an empty pair inherits the route the
	// conversation actually used (the log's last request/header).
	Provider string
	Model    string
}

// Config is the resolved and validated plugin configuration.
type Config struct {
	FallbackMaxWords int
	FallbackMaxBytes int
	MaxTitleBytes    int
	LLM              LlmConfig
}

// resolveConfig validates one untrusted config map (yaml-decoded) and
// returns the detached resolved config.
func resolveConfig(m map[string]any) (Config, error) {
	cfg := Config{
		FallbackMaxWords: defaultFallbackMaxWords,
		FallbackMaxBytes: defaultFallbackMaxBytes,
		MaxTitleBytes:    MaxTitleBytes,
		LLM: LlmConfig{
			Auto:                true,
			Mode:                ModeFirstPrompt,
			TargetWords:         defaultTargetWords,
			TargetCjkCharacters: defaultTargetCjkCharacters,
			MaxInputBytes:       defaultMaxInputBytes,
			MaxOutputTokens:     defaultMaxOutputTokens,
			TimeoutMs:           defaultTimeoutMs,
			ReasoningEffort:     defaultReasoningEffort,
		},
	}
	if m == nil {
		return cfg, nil
	}
	if v, ok := intVal(m["fallbackMaxWords"]); ok {
		if v <= 0 {
			return cfg, fmt.Errorf("session-title: fallbackMaxWords must be positive")
		}
		cfg.FallbackMaxWords = v
	}
	if v, ok := intVal(m["fallbackMaxBytes"]); ok {
		if v <= 0 {
			return cfg, fmt.Errorf("session-title: fallbackMaxBytes must be positive")
		}
		cfg.FallbackMaxBytes = v
	}
	if v, ok := intVal(m["maxTitleBytes"]); ok {
		if v <= 0 {
			return cfg, fmt.Errorf("session-title: maxTitleBytes must be positive")
		}
		cfg.MaxTitleBytes = v
	}
	if cfg.FallbackMaxBytes > cfg.MaxTitleBytes {
		return cfg, fmt.Errorf("session-title: fallbackMaxBytes (%d) must not exceed maxTitleBytes (%d)",
			cfg.FallbackMaxBytes, cfg.MaxTitleBytes)
	}
	llm, ok := m["llm"].(map[string]any)
	if !ok {
		return cfg, nil
	}
	if v, ok := llm["auto"].(bool); ok {
		cfg.LLM.Auto = v
	}
	if v, ok := llm["mode"].(string); ok && v != "" {
		if v != ModeFirstPrompt && v != ModeAllPrompts {
			return cfg, fmt.Errorf("session-title: llm.mode (%q) must be %q or %q", v, ModeFirstPrompt, ModeAllPrompts)
		}
		cfg.LLM.Mode = v
	}
	for key, field := range map[string]*int{
		"targetWords":         &cfg.LLM.TargetWords,
		"targetCjkCharacters": &cfg.LLM.TargetCjkCharacters,
		"maxInputBytes":       &cfg.LLM.MaxInputBytes,
		"maxOutputTokens":     &cfg.LLM.MaxOutputTokens,
		"timeoutMs":           &cfg.LLM.TimeoutMs,
	} {
		v, ok := intVal(llm[key])
		if !ok {
			continue
		}
		if v <= 0 {
			return cfg, fmt.Errorf("session-title: llm.%s must be positive", key)
		}
		*field = v
	}
	if v, ok := llm["reasoningEffort"].(string); ok {
		cfg.LLM.ReasoningEffort = v
	}
	p, pok := llm["provider"].(string)
	md, mok := llm["model"].(string)
	if pok != mok || (p == "") != (md == "") {
		return cfg, fmt.Errorf("session-title: llm.provider and llm.model must be set together as an empty or non-empty pair")
	}
	cfg.LLM.Provider, cfg.LLM.Model = p, md
	return cfg, nil
}

// intVal narrows a yaml-decoded number (int) or JSON float64.
func intVal(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}
