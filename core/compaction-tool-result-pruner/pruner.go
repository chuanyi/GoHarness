// Package toolresultpruner is the Go port of
// @deepseek-ai/dsh-compaction-tool-result-pruner: a replay-safe,
// model-free pruning service that replaces over-budget tool-result
// text with head + marker + tail while preserving rich-block order.
//
// Text slicing is by Unicode code point (not UTF-16 code unit), so a
// retained boundary cannot split a surrogate pair. The pruner walks
// the session's current surface nodes, replaces every over-budget
// `tool/result` event with one of bounded size, and emits a
// `compaction/prune` shadow-price event right before each replacement
// so consumers can subtract the shadowed node without per-node state.
//
// In this Go adaptation the optional `tokenMeter` is read with a
// graceful fallback to 0 (dsh @deepseek-ai/dsh-token-meter lands in
// P1-8). When tokenMeter is mounted the estimate flows through.
package toolresultpruner

import (
	"unicode/utf8"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/llm/llm"
)

// PluginName is the cordis plugin name (dsh: 'compaction-tool-result-pruner').
const PluginName = "compaction-tool-result-pruner"

// ServiceName is the cordis service key (dsh: 'toolResultPruner').
const ServiceName = "toolResultPruner"

// EventPrune is the compaction/prune emit (dsh session event merge).
var EventPrune = cordis.NewEmitEvent[PrunePayload]("compaction/prune")

// Defaults mirrors dsh DEFAULTS.
var Defaults = PruneConfig{
	ThresholdChars: 15000,
	HeadChars:      1500,
	TailChars:      1500,
}

// PruneMarker is the literal that replaces the removed middle (dsh
// PRUNE_MARKER).
const PruneMarker = "<pruned>"

// PruneConfig is the plugin configuration (dsh ToolResultPruneConfig).
type PruneConfig struct {
	ThresholdChars int `json:"thresholdChars"`
	HeadChars      int `json:"headChars"`
	TailChars      int `json:"tailChars"`
}

// PrunePayload is the compaction/prune event payload (dsh shadow-price).
type PrunePayload struct {
	ShadowedRange struct {
		Start int `json:"start"`
		End   int `json:"end"`
	} `json:"shadowedRange"`
	ShadowedSeqs       []int `json:"shadowedSeqs"`
	ShadowedTokenCount int   `json:"shadowedTokenCount"`
}

// Plugin is the registered Plugin.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, config any) error {
			cfg := resolveConfig(config)
			svc := &Pruner{config: cfg}
			if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
				return err
			}
			return nil
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

func resolveConfig(config any) PruneConfig {
	c := Defaults
	if config != nil {
		if m, ok := config.(map[string]any); ok {
			if v, ok := asInt(m["thresholdChars"]); ok && v > 0 {
				c.ThresholdChars = v
			}
			if v, ok := asInt(m["headChars"]); ok && v >= 0 {
				c.HeadChars = v
			}
			if v, ok := asInt(m["tailChars"]); ok && v >= 0 {
				c.TailChars = v
			}
		}
	}
	if c.HeadChars+c.TailChars >= c.ThresholdChars {
		c.HeadChars = c.ThresholdChars / 4
		c.TailChars = c.ThresholdChars / 4
	}
	return c
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

// Pruner is the ctx service.
type Pruner struct {
	config PruneConfig
}

// NewForTest builds a Pruner with explicit config — test helper that
// bypasses the cordis provider chain (dsh: ToolResultPruner instances
// are produced by apply; for unit tests we just construct directly).
func NewForTest(c PruneConfig) *Pruner { return &Pruner{config: c} }

// Config returns the resolved config.
func (p *Pruner) Config() PruneConfig { return p.config }

// MeasureContent counts Unicode code points across text blocks.
func (p *Pruner) MeasureContent(blocks []llm.ContentBlock) int {
	chars := 0
	for _, b := range blocks {
		if b.Type == llm.BlockText {
			chars += utf8.RuneCountInString(b.Text)
		}
	}
	return chars
}

// PruneContent returns a pruned copy when over-budget; nil when within budget.
func (p *Pruner) PruneContent(blocks []llm.ContentBlock) []llm.ContentBlock {
	totalChars := p.MeasureContent(blocks)
	if totalChars <= p.config.ThresholdChars {
		return nil
	}
	removedStart := p.config.HeadChars
	removedEnd := totalChars - p.config.TailChars
	pruned := make([]llm.ContentBlock, 0, len(blocks))
	consumed := 0
	markerInserted := false
	for _, block := range blocks {
		if block.Type != llm.BlockText {
			pruned = append(pruned, block)
			continue
		}
		points := []rune(block.Text)
		blockStart := consumed
		blockEnd := blockStart + len(points)
		headEnd := minInt(len(points), maxInt(0, removedStart-blockStart))
		tailStart := minInt(len(points), maxInt(0, removedEnd-blockStart))
		intersectsRemoved := blockStart < removedEnd && blockEnd > removedStart
		marker := ""
		if intersectsRemoved && !markerInserted {
			marker = PruneMarker
			markerInserted = true
		}
		text := string(points[:headEnd]) + marker + string(points[tailStart:])
		if len(text) > 0 {
			pruned = append(pruned, llm.ContentBlock{
				Type: block.Type,
				Text: text,
			})
		}
		consumed = blockEnd
	}
	if !markerInserted {
		return nil
	}
	charsAfter := p.MeasureContent(pruned)
	if charsAfter > p.config.ThresholdChars || charsAfter >= totalChars {
		return nil
	}
	return pruned
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
