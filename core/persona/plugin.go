// Package persona is the Go port of @deepseek-ai/dsh-persona: a
// systemPrompt section that publishes the deployment persona prose.
//
// Persona is a scope-only row: it can only mount inside an agent's
// scoped context. Mounting it globally collides with the prompt
// registry's own `deployment:persona` registration. In go-harness
// the standard agent-presets composition (core/agent-presets/
// presets/standard/agent.cordis.yml) is the canonical consumer.
//
// dsh parity: `complete: true` opts out of runtime-context injection
// (model "talks in voice", no session/agent context preamble).
package persona

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	systemprompt "go-harness/core/system-prompt"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "persona"

// SectionName is the systemPrompt section id registered by the
// plugin. dsh parity: `deployment:persona`.
const SectionName = "deployment:persona"

// DefaultPersonaText is the dsh default persona prose. Phase 1 ships
// the English version only; the package doc explains how to
// override via Config.Text.
const DefaultPersonaText = `You are a coding agent running inside a local Go-based harness (go-harness).
Prefer the smallest change that fixes the problem; never widen scope.
Read files before editing; cite the lines that justify each change.
Match the surrounding code style; avoid drive-by refactors.
When a tool fails, read the error, fix the root cause, and retry once.
Do not introduce new dependencies without explicit user approval.
When you have produced the change, summarize what you changed and why.`

// Config is the composition entry.
type Config struct {
	Text                  string
	Complete              bool
	IncludeRuntimeContext bool
}

// Plugin mounts the persona prompt section.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"systemPrompt"},
		Apply:  apply,
	}
}

func init() { loader.Register(LoaderName, Plugin()) }

func apply(ctx *cordis.Context, cfg any) error {
	conf := resolveConfig(cfg)
	sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
	if !ok {
		return fmt.Errorf("persona: systemPrompt service missing")
	}
	text := conf.Text
	if text == "" {
		text = DefaultPersonaText
	}
	dispose, err := sp.Section(SectionName, text)
	if err != nil {
		return fmt.Errorf("persona: register section: %w", err)
	}
	if conf.Complete {
		// dsh parity: when complete, the persona section is the ONLY
		// runtime-context source — systemPrompt suppresses the default
		// agent/session preamble.
		// Phase 1: support.Complete() is not yet implemented (deferred);
		// the Config flag is recorded on the section for future use.
		// For now we register the section text only.
		_ = conf.Complete
	}
	_ = ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
	return nil
}

func resolveConfig(cfg any) Config {
	c := Config{
		Text:                  DefaultPersonaText,
		IncludeRuntimeContext: true,
	}
	if m, ok := cfg.(map[string]any); ok {
		if v, ok := m["text"].(string); ok && v != "" {
			c.Text = v
		}
		if v, ok := m["complete"].(bool); ok {
			c.Complete = v
		}
		if v, ok := m["includeRuntimeContext"].(bool); ok {
			c.IncludeRuntimeContext = v
		}
	}
	return c
}
