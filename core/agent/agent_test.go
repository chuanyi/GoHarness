package agent

import (
	"context"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// stubAgent is a minimal Agent for registry tests.
type stubAgent struct {
	id   string
	actx *cordis.Context
	sess *session.Session
}

func (s *stubAgent) ID() string                                      { return s.id }
func (s *stubAgent) Ctx() *cordis.Context                            { return s.actx }
func (s *stubAgent) Session() *session.Session                       { return s.sess }
func (s *stubAgent) Options() CreateAgentOptions                     { return CreateAgentOptions{} }
func (s *stubAgent) Status() string                                  { return "idle" }
func (s *stubAgent) Send(llm.Message) error                          { return nil }
func (s *stubAgent) Followup(llm.Message) error                      { return nil }
func (s *stubAgent) Cancel() error                                   { return nil }
func (s *stubAgent) CancelWithCause(AgentCancelCause) error          { return nil }
func (s *stubAgent) CancelKeepInbox() error                          { return nil }
func (s *stubAgent) CancelKeepInboxWithCause(AgentCancelCause) error { return nil }
func (s *stubAgent) WhenIdle() <-chan struct{}                       { return nil }
func (s *stubAgent) RemoveInboxItem(string) bool                     { return false }
func (s *stubAgent) EditInboxItem(string, []llm.ContentBlock) bool   { return false }
func (s *stubAgent) Selection() *ModelSelectionRef                   { return nil }
func (s *stubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

type stubFactory struct{ created int }

func (f *stubFactory) CreateAgent(actx *cordis.Context, opts CreateAgentOptions) (Agent, error) {
	f.created++
	return &stubAgent{id: opts.ID, actx: actx}, nil
}

func (f *stubFactory) Resume(actx *cordis.Context, id string) (Agent, error) {
	return f.CreateAgent(actx, CreateAgentOptions{ID: id})
}

// bootRegistry mounts the session and agent plugins and returns the registry
// plus the root context.
func bootRegistry(t *testing.T) (*cordis.Context, *AgentRegistry) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(session.Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Plugin(Plugin(), nil); err != nil {
		t.Fatal(err)
	}
	reg, ok := cordis.GetAs[*AgentRegistry](ctx, "agents")
	if !ok {
		t.Fatal("agents service not provided")
	}
	return ctx, reg
}

func TestCreateRegistersAgentAndEmitsScopedEvent(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})

	// Root listener WITHOUT Global must NOT see agent-scoped events (§3.3).
	rootSeen := 0
	if _, err := cordis.On(ctx, AgentCreated, func(CreatedPayload) { rootSeen++ }); err != nil {
		t.Fatal(err)
	}
	// A global observer sees every agent.
	globalSeen := 0
	if _, err := cordis.OnWithOptions(ctx, AgentCreated, cordis.ListenerOptions{Global: true}, func(CreatedPayload) { globalSeen++ }); err != nil {
		t.Fatal(err)
	}

	a, err := reg.Create(ctx, CreateAgentOptions{ID: "agent_1", Provider: "mock", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	// A listener on agent_1's subtree receives only agent_1's own events.
	scopedSeen := 0
	if _, errOn := cordis.On(a.Ctx(), AgentCreated, func(CreatedPayload) { scopedSeen++ }); errOn != nil {
		t.Fatal(err)
	}
	_, err = reg.Create(ctx, CreateAgentOptions{ID: "agent_2", Provider: "mock", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if scopedSeen != 0 {
		t.Fatalf("agent_1 subtree saw %d events of agent_2, want 0", scopedSeen)
	}

	if rootSeen != 0 {
		t.Fatalf("root listener without Global saw %d agent events, want 0", rootSeen)
	}
	if globalSeen != 2 {
		t.Fatalf("global listener saw %d agent events, want 2", globalSeen)
	}

	// The dispose event of agent_1 DOES reach its own subtree.
	disposed := 0
	if _, err := cordis.On(a.Ctx(), AgentDisposed, func(DisposedPayload) { disposed++ }); err != nil {
		t.Fatal(err)
	}
	if err := reg.Dispose("agent_1"); err != nil {
		t.Fatal(err)
	}
	if disposed != 1 {
		t.Fatalf("agent_1 subtree saw %d dispose events, want 1", disposed)
	}

	// The agent context is an isolated subtree: the root-scoped agents
	// service is invisible inside it (services provided inside would shadow
	// the outer scope).
	if _, ok := cordis.GetAs[Agent](a.Ctx(), "agents"); ok {
		t.Fatal("agents service leaked into the isolated subtree")
	}
	// Only agent_2 remains after agent_1's dispose.
	if len(reg.List()) != 1 {
		t.Fatalf("registry lists %d agents, want 1", len(reg.List()))
	}
}

func TestCreateWithoutFactoryFails(t *testing.T) {
	ctx, reg := bootRegistry(t)
	_, err := reg.Create(ctx, CreateAgentOptions{ID: "x"})
	if err == nil {
		t.Fatal("Create without factory must fail")
	}
}

func TestDisposeFiresScopedEvent(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})
	a, err := reg.Create(ctx, CreateAgentOptions{ID: "agent_1"})
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	if _, err := cordis.On(a.Ctx(), AgentDisposed, func(DisposedPayload) { seen++ }); err != nil {
		t.Fatal(err)
	}
	if err := reg.Dispose("agent_1"); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Fatalf("agent/disposed fired %d times, want 1", seen)
	}
	if _, ok := reg.Get("agent_1"); ok {
		t.Fatal("agent still registered after dispose")
	}
}
