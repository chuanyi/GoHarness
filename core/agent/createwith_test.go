package agent

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
)

// TestCreateWithSetupAndRollback: setup runs before publication; a setup
// failure rolls the creation back completely (no registry entry, no
// session, no agent/created).
func TestCreateWithSetupAndRollback(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})

	created := 0
	dispose, err := cordis.OnWithOptions(ctx, AgentCreated, cordis.ListenerOptions{Global: true}, func(CreatedPayload) { created++ })
	if err != nil {
		t.Fatal(err)
	}
	defer dispose()

	setupRan := 0
	_, err = reg.CreateWith(ctx, CreateAgentOptions{
		ID: "child_1",
		Setup: func(actx *cordis.Context, a Agent) (func() error, error) {
			setupRan++
			return nil, errSetup
		},
	})
	if err == nil {
		t.Fatal("CreateWith must propagate the setup failure")
	}
	if setupRan != 1 {
		t.Fatalf("setup ran %d times, want 1", setupRan)
	}
	if created != 0 {
		t.Fatalf("agent/created fired %d times on a rolled-back creation", created)
	}
	if _, ok := reg.Get("child_1"); ok {
		t.Fatal("rolled-back agent still registered")
	}
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	if _, ok := store.Get("child_1"); ok {
		t.Fatal("rolled-back session still in the store")
	}
}

// TestCreateWithCollisionFailsLoud: a reserved id (live agent or existing
// session) is a caller error — the subagent seam relies on this.
func TestCreateWithCollisionFailsLoud(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})

	if _, err := reg.CreateWith(ctx, CreateAgentOptions{ID: "agent_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CreateWith(ctx, CreateAgentOptions{ID: "agent_1"}); err == nil {
		t.Fatal("second CreateWith on a live agent must fail")
	}
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	store.Prepare("sess_only", session.PrepareOptions{})
	if _, err := reg.CreateWith(ctx, CreateAgentOptions{ID: "sess_only"}); err == nil {
		t.Fatal("CreateWith on an existing session must fail")
	}
}

// TestCreateWithDisposerRunsAtDispose: the setup disposer runs exactly once
// when the registry disposes the agent.
func TestCreateWithDisposerRunsAtDispose(t *testing.T) {
	ctx, reg := bootRegistry(t)
	reg.SetFactory(&stubFactory{})

	disposed := 0
	a, err := reg.CreateWith(ctx, CreateAgentOptions{
		ID: "child_2",
		Setup: func(actx *cordis.Context, a Agent) (func() error, error) {
			return func() error { disposed++; return nil }, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if disposed != 0 {
		t.Fatal("disposer must not run before disposal")
	}
	if err := reg.Dispose("child_2"); err != nil {
		t.Fatal(err)
	}
	if disposed != 1 {
		t.Fatalf("disposer ran %d times, want 1", disposed)
	}
	_ = a
}

var errSetup = errSetupValue{}

type errSetupValue struct{}

func (errSetupValue) Error() string { return "setup failed" }
