package compactionbasic

// Config resolution for compaction-basic (dsh config.ts port). One
// deliberate deviation: dsh resolves the model's context window through the
// adapter registry (llm.resolveModelInfo); go-harness has no model registry,
// so the window comes from config (default 65536).

import "fmt"

// Defaults (dsh DEFAULT_THRESHOLD_RATIO / DEFAULT_RETAIN_RATIO / 8192).
const (
	defaultThresholdRatio = 0.8
	defaultRetainRatio    = 0.16
	defaultMaxTokens      = 8192
	defaultContextWindow  = 65536
)

// Config is the resolved and validated plugin configuration.
type Config struct {
	ThresholdRatio        float64
	RetainRatio           float64 // when RetainTokens == 0
	RetainTokens          int
	SummarizationProvider string // empty pair = inherit conversation target
	SummarizationModel    string
	MaxTokens             int
	CompactionRetries     int
	MaxOverflowRetries    int
	ContextWindow         int
	Auto                  bool
}

// resolveConfig validates one untrusted config map (yaml-decoded) and
// returns the detached resolved config (dsh resolveConfig).
func resolveConfig(m map[string]any) (Config, error) {
	cfg := Config{
		ThresholdRatio:     defaultThresholdRatio,
		RetainRatio:        defaultRetainRatio,
		MaxTokens:          defaultMaxTokens,
		CompactionRetries:  1,
		MaxOverflowRetries: 1,
		ContextWindow:      defaultContextWindow,
		Auto:               true,
	}
	if m == nil {
		return cfg, nil
	}
	if v, ok := m["thresholdRatio"].(float64); ok {
		if v <= 0 || v > 1 {
			return cfg, fmt.Errorf("compaction-basic: thresholdRatio (%v) must be in (0, 1]", v)
		}
		cfg.ThresholdRatio = v
	}
	if v, ok := m["retainRatio"].(float64); ok {
		if v <= 0 || v > 1 {
			return cfg, fmt.Errorf("compaction-basic: retainRatio (%v) must be in (0, 1]", v)
		}
		cfg.RetainRatio = v
	}
	if v, ok := intVal(m["retainTokens"]); ok {
		if v < 0 {
			return cfg, fmt.Errorf("compaction-basic: retainTokens must be non-negative")
		}
		if _, hasRatio := m["retainRatio"]; hasRatio {
			return cfg, fmt.Errorf("compaction-basic: retainRatio and retainTokens are mutually exclusive")
		}
		cfg.RetainTokens = v
		cfg.RetainRatio = 0
	}
	if cfg.RetainRatio >= cfg.ThresholdRatio {
		return cfg, fmt.Errorf("compaction-basic: retainRatio (%v) must be less than thresholdRatio (%v)", cfg.RetainRatio, cfg.ThresholdRatio)
	}
	p, pok := m["summarizationProvider"].(string)
	md, mok := m["summarizationModel"].(string)
	if pok != mok || (p == "") != (md == "") {
		return cfg, fmt.Errorf("compaction-basic: summarizationProvider and summarizationModel must be set together as an empty or non-empty pair")
	}
	cfg.SummarizationProvider, cfg.SummarizationModel = p, md
	if v, ok := intVal(m["maxTokens"]); ok {
		if v <= 0 {
			return cfg, fmt.Errorf("compaction-basic: maxTokens must be positive")
		}
		cfg.MaxTokens = v
	}
	if v, ok := intVal(m["compactionRetries"]); ok {
		if v < 0 {
			return cfg, fmt.Errorf("compaction-basic: compactionRetries must be non-negative")
		}
		cfg.CompactionRetries = v
	}
	if v, ok := intVal(m["maxOverflowRetries"]); ok {
		if v < 0 {
			return cfg, fmt.Errorf("compaction-basic: maxOverflowRetries must be non-negative")
		}
		cfg.MaxOverflowRetries = v
	}
	if v, ok := intVal(m["contextWindow"]); ok {
		if v <= 0 {
			return cfg, fmt.Errorf("compaction-basic: contextWindow must be a positive integer")
		}
		cfg.ContextWindow = v
	}
	if v, ok := m["auto"].(bool); ok {
		cfg.Auto = v
	}
	return cfg, nil
}

// spec is the concrete token budget for one routed target (dsh
// ResolvedCompactSpec).
type spec struct {
	ThresholdTokens int
	RetainTokens    int
	MaxTokens       int
}

// resolveSpec scales the resolved config into concrete budgets.
func (cfg Config) resolveSpec() spec {
	threshold := int(float64(cfg.ContextWindow) * cfg.ThresholdRatio)
	retain := cfg.RetainTokens
	if retain == 0 {
		retain = int(float64(cfg.ContextWindow) * cfg.RetainRatio)
	}
	if retain >= threshold {
		// 配置校验已挡掉大部分；窗口极小化时把保留压到阈值之下。
		retain = threshold / 2
	}
	return spec{ThresholdTokens: threshold, RetainTokens: retain, MaxTokens: cfg.MaxTokens}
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
