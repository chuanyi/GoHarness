// The in-process SPAWN subagent backend (dsh
// subagent-spawn-in-process): a provider whose children start FRESH on the
// same process — own session, own system prompt, zero parent context. The
// cheapest transport, reusing the registry's quiescent teardown.
package subagentinprocess

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/subagent"
)

// SpawnProvider is the spawn backend. Supports every start-time
// capability: depthLimit (it constructs the child, so it can enforce a
// recursion cap), outputSchema (the scoped structured runtime), and
// toolFilter/persona (per-agent overlays applied in the child's creation
// window).
type SpawnProvider struct {
	name string
	// ctx is the registration context: service lookups (agents, tools)
	// resolve here, because an agent-scoped context masks the agents
	// service by isolation.
	ctx *cordis.Context
}

// NewSpawnProvider builds the provider under its registry name (dsh config
// providerName, default "spawn").
func NewSpawnProvider(ctx *cordis.Context, name string) *SpawnProvider {
	return &SpawnProvider{name: name, ctx: ctx}
}

// Name returns the registry name.
func (p *SpawnProvider) Name() string { return p.name }

// Capabilities advertises every start-time capability.
func (p *SpawnProvider) Capabilities() subagent.Capabilities {
	return subagent.Capabilities{OutputSchema: true, DepthLimit: true, ToolFilter: true, Persona: true}
}

// InheritsParentContext reports false: a spawned child starts fresh — it
// never sees the parent conversation.
func (p *SpawnProvider) InheritsParentContext() bool { return false }

// Start establishes a fresh child through the shared driver.
func (p *SpawnProvider) Start(req *subagent.ResolvedStartRequest) (*subagent.Run, error) {
	return StartInProcessRun(p.ctx, req, nil)
}

// PrepareContinuable contributes no seed: a spawned child starts fresh,
// and the continuation manager owns every later operation on it (dsh
// spawn prepareContinuable).
func (p *SpawnProvider) PrepareContinuable(req *subagent.ContinuableCreateRequest) (subagent.ContinuableCreateSpec, error) {
	return subagent.ContinuableCreateSpec{}, nil
}

func init() { loader.Register("subagent-spawn-in-process", PluginSpawn()) }

// PluginSpawn builds the registration plugin for the spawn backend.
func PluginSpawn() *cordis.Plugin {
	return providerPlugin("subagent-spawn-in-process", "spawn", func(ctx *cordis.Context, name string) subagent.Provider {
		return NewSpawnProvider(ctx, name)
	})
}

// providerPlugin builds the shared registration plugin shape for both
// in-process backends (dsh: inject = ['subagents'] only — the tools
// service resolves inside the child's creation window).
func providerPlugin(id, defaultName string, build func(ctx *cordis.Context, name string) subagent.Provider) *cordis.Plugin {
	return &cordis.Plugin{
		Name:   id,
		Inject: []string{"subagents"},
		Apply: func(ctx *cordis.Context, config any) error {
			runtime, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
			if !ok {
				return fmt.Errorf("%s: subagents service missing", id)
			}
			name := defaultName
			if m, ok := config.(map[string]any); ok {
				if n, ok := m["providerName"].(string); ok && n != "" {
					name = n
				}
			}
			dispose, err := runtime.RegisterProvider(build(ctx, name))
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error { dispose(); return nil }, nil
			})
		},
	}
}
