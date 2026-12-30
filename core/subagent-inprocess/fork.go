// The in-process FORK subagent backend (dsh
// subagent-fork-in-process): a provider that runs each child as a child
// Agent SEEDED with a prefix of the parent's session log — so the child
// inherits the parent's conversation context instead of starting fresh.
// The seed ends at the last turn/end: the current tool-call turn is
// unbalanced and cannot be replayed as a valid child session.
package subagentinprocess

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/core/subagent"
)

// ForkProvider is the fork backend. Same capability advertisement as
// spawn; the child IS seeded with the parent's completed-turn prefix.
type ForkProvider struct {
	name string
	// ctx is the registration context (see SpawnProvider).
	ctx *cordis.Context
}

// NewForkProvider builds the provider under its registry name (dsh config
// providerName, default "fork").
func NewForkProvider(ctx *cordis.Context, name string) *ForkProvider {
	return &ForkProvider{name: name, ctx: ctx}
}

// Name returns the registry name.
func (p *ForkProvider) Name() string { return p.name }

// Capabilities advertises every start-time capability.
func (p *ForkProvider) Capabilities() subagent.Capabilities {
	return subagent.Capabilities{OutputSchema: true, DepthLimit: true, ToolFilter: true, Persona: true}
}

// InheritsParentContext reports true: a forked child IS seeded with the
// parent's completed-turn prefix.
func (p *ForkProvider) InheritsParentContext() bool { return true }

// Start establishes a seeded child through the shared driver. Only pass a
// seed when there's a completed turn to inherit; an empty seed is
// equivalent to a fresh child, so omit it to keep the session unseeded.
func (p *ForkProvider) Start(req *subagent.ResolvedStartRequest) (*subagent.Run, error) {
	return StartInProcessRun(p.ctx, req, CompletedTurnPrefix(req.Parent.Session()))
}

// PrepareContinuable captures the fork prefix ONCE, at creation: it
// becomes part of the child's own durable transcript, so a later cold
// resume replays that prefix instead of re-forking the parent's newer
// history (dsh fork prepareContinuable).
func (p *ForkProvider) PrepareContinuable(req *subagent.ContinuableCreateRequest) (subagent.ContinuableCreateSpec, error) {
	return subagent.ContinuableCreateSpec{Seed: CompletedTurnPrefix(req.Parent.Session())}, nil
}

func init() { loader.Register("subagent-fork-in-process", PluginFork()) }

// PluginFork builds the registration plugin for the fork backend.
func PluginFork() *cordis.Plugin {
	return providerPlugin("subagent-fork-in-process", "fork", func(ctx *cordis.Context, name string) subagent.Provider {
		return NewForkProvider(ctx, name)
	})
}

// CompletedTurnPrefix is the balanced completed-turn prefix of a parent's
// log: every event up to and including the last turn/end (dsh
// completedTurnPrefix). The in-flight turn is excluded; before any
// completed turn the child starts fresh. Because live sequence numbers
// equal array indexes, the result remains a valid seed beginning at
// sequence zero.
func CompletedTurnPrefix(s *session.Session) []session.Event {
	events := s.Events()
	lastEnd := -1
	for i, ev := range events {
		if ev.Type == "turn/end" {
			lastEnd = i
		}
	}
	if lastEnd < 0 {
		return nil
	}
	return events[:lastEnd+1]
}
