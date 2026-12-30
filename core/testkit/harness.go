// Harness is the canonical Phase C.2 test fixture: a mounted agent-loop
// plugin stack on a freshly built cordis.Context, with the LLM adapter
// swapped for a deterministic one and (optionally) the gateway Hub wired
// to a frame recorder. Tests drive the harness via Ctx, Gateway, Recorder,
// or Adapter — never by hand-mounting plugins.
//
// # Why Boot(t, opts...) and not a struct literal
//
// Boot composes the minimal agent-loop set (system-prompt, session, llm,
// tools, todo, agent, agent-loop — see core/agent-loop/testsupport.go) and
// applies each WithX option in order. This keeps the canonical boot
// sequence in one place, so a future plugin addition (Phase D's coverage
// gate) lands in testkit first and ripples to every test.
//
// The BootForTest in core/agent-loop/testsupport.go is now a thin wrapper
// over testkit.Boot so existing tests don't break. New code goes through
// testkit.Boot.
package testkit

import (
	"testing"

	"gocordis/cordis"

	agentpkg "go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	sessionpkg "go-harness/core/session"
	systemprompt "go-harness/core/system-prompt"
	todo "go-harness/core/todo"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// Harness is the mounted test fixture. The fields are public for tests
// that need direct ctx / adapter / recorder access; the discipline is
// "drive via the helpers, not via ctx internals".
type Harness struct {
	Ctx      *cordis.Context
	Adapter  *ScriptedAdapter // nil when the caller wired their own adapter
	Recorder *Recorder        // nil when the caller did not request one
}

// Option configures a Boot call. Compose via WithX(...) helpers below.
type Option func(*bootState)

type bootState struct {
	adapter  llm.Adapter
	provider string // the route id under which the adapter registers
	recorder *Recorder
	plugins  []PluginMount // future: tests opt into extra plugins
}

// PluginMount is one extra plugin the harness should mount beyond the
// agent-loop minimum. Reserved for tests that exercise a specific plugin
// (Phase C.3+ work) — Phase C.2 tests do not need it.
type PluginMount struct {
	Name   string
	Plugin *cordis.Plugin
}

// WithAdapter wires a custom llm.Adapter into the runtime. The route id
// defaults to "testkit" — tests that need a different id use
// WithAdapterAs(...).
func WithAdapter(a llm.Adapter) Option {
	return func(s *bootState) { s.adapter = a }
}

// WithAdapterAs is WithAdapter + a custom provider route id. Phase C.1's
// session-model-switch snapshot uses this to mimic the
// "user switched from deepseek to bing" wire shape.
func WithAdapterAs(provider string, a llm.Adapter) Option {
	return func(s *bootState) {
		s.adapter = a
		s.provider = provider
	}
}

// WithRecorder attaches a frame recorder to the gateway Hub (when a
// gateway exists). The caller owns the recorder's lifecycle — Boot only
// wires it; Reset is the caller's responsibility between sub-tests.
func WithRecorder(r *Recorder) Option {
	return func(s *bootState) { s.recorder = r }
}

// WithPlugins adds extra plugins to the mount sequence. The mount order
// is: agent-loop minimum, then WithPlugins in the order supplied. Phase
// C.2 does not use this; it's a forward-looking seam.
func WithPlugins(extra ...PluginMount) Option {
	return func(s *bootState) { s.plugins = append(s.plugins, extra...) }
}

// Boot mounts the agent-loop minimum on a fresh cordis.Context and applies
// the options. The returned Harness owns the ctx — tests do not need to
// dispose it; testing.T's Cleanup chain handles teardown.
//
// BootForTest (core/agent-loop/testsupport.go) is a thin wrapper for
// backward compatibility — new code calls testkit.Boot directly.
func Boot(t *testing.T, opts ...Option) *Harness {
	t.Helper()

	state := &bootState{provider: "testkit"}
	for _, opt := range opts {
		opt(state)
	}
	if state.adapter == nil {
		state.adapter = NewScripted(TextTurn("(no adapter wired)"))
	}

	ctx := cordis.New()
	mount := func(p *cordis.Plugin) {
		t.Helper()
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("testkit.Boot: mount %s: %v", p.Name, err)
		}
	}
	mount(systemprompt.Plugin())
	mount(sessionpkg.Plugin())
	mount(llm.Plugin())
	mount(tools.Plugin())
	mount(todo.Plugin())
	mount(agentpkg.Plugin())
	mount(agentloop.Plugin())
	for _, extra := range state.plugins {
		mount(extra.Plugin)
	}

	llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if !ok {
		t.Fatal("testkit.Boot: llm service missing after plugin mount")
	}
	if _, err := llmrt.RegisterAdapter([]string{state.provider}, state.adapter); err != nil {
		t.Fatalf("testkit.Boot: register adapter: %v", err)
	}

	h := &Harness{Ctx: ctx}
	if sa, ok := state.adapter.(*ScriptedAdapter); ok {
		h.Adapter = sa
	}
	if state.recorder != nil {
		h.Recorder = state.recorder
	}
	return h
}

// Adapter returns the ScriptedAdapter wired into the harness, or nil
// when the caller wired a custom non-ScriptedAdapter. The common case
// (testkit.NewScripted(...)) gets a non-nil result.
func (h *Harness) Scripted() *ScriptedAdapter { return h.Adapter }
