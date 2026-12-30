package sandboxpolicy_test

import (
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/sandbox"
	sandboxpolicy "go-harness/core/sandbox-policy"
	"go-harness/core/session"
)

// fakeBackend records every Confine call. Used by tests that exercise
// SetConfineBackend → Confine dispatch without going through the real
// runner.
type fakeBackend struct {
	mu        sync.Mutex
	calls     []sandbox.ConfineRequest
	available bool
	resp      sandbox.ConfineResponse
	err       error
}

func (b *fakeBackend) Available() bool { return b.available }

func (b *fakeBackend) Confine(req sandbox.ConfineRequest) (sandbox.ConfineResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, req)
	return b.resp, b.err
}

func newPolicy(t *testing.T) (*cordis.Context, *sandboxpolicy.Policy) {
	t.Helper()
	ctx := cordis.New()
	ss := session.NewStore(ctx)
	ss.Prepare("agent_1", session.PrepareOptions{})
	return ctx, sandboxpolicy.NewPolicy(ctx, ss)
}

// TestLoaderAndServiceKeysPinned pins the loader key + cordis service
// key so cordis.yml entries and downstream consumers can rely on them.
func TestLoaderAndServiceKeysPinned(t *testing.T) {
	if sandboxpolicy.LoaderName != "sandbox-policy" {
		t.Fatalf("LoaderName drift: %q", sandboxpolicy.LoaderName)
	}
	if sandboxpolicy.ServiceName != "sandboxPolicy" {
		t.Fatalf("ServiceName drift: %q", sandboxpolicy.ServiceName)
	}
	if sandboxpolicy.ModeReadOnly != "read-only" ||
		sandboxpolicy.ModeWorkspaceWrite != "workspace-write" ||
		sandboxpolicy.ModeDangerFullAccess != "danger-full-access" {
		t.Fatalf("mode constants drift: %q / %q / %q",
			sandboxpolicy.ModeReadOnly,
			sandboxpolicy.ModeWorkspaceWrite,
			sandboxpolicy.ModeDangerFullAccess)
	}
}

func TestDefaultModeIsWorkspaceWrite(t *testing.T) {
	_, p := newPolicy(t)
	if got := p.ModeFor("agent_1"); got != sandboxpolicy.ModeWorkspaceWrite {
		t.Fatalf("default mode = %q, want workspace-write", got)
	}
	if p.ModeFor("no_such_agent") != sandboxpolicy.ModeWorkspaceWrite {
		t.Fatal("unknown agent must fall back to workspace-write")
	}
}

func TestSetModeDurableAndEventFires(t *testing.T) {
	ctx, p := newPolicy(t)
	fired := 0
	if _, err := cordis.On(ctx, sandboxpolicy.ModeEvent, func(pl sandboxpolicy.ModePayload) {
		if pl.AgentID == "agent_1" && pl.Mode == sandboxpolicy.ModeReadOnly {
			fired++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetMode("agent_1", sandboxpolicy.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("sandbox/mode fired %d times, want 1", fired)
	}
	if got := p.ModeFor("agent_1"); got != sandboxpolicy.ModeReadOnly {
		t.Fatalf("mode = %q, want read-only", got)
	}
	// Latest wins.
	if err := p.SetMode("agent_1", sandboxpolicy.ModeDangerFullAccess); err != nil {
		t.Fatal(err)
	}
	if got := p.ModeFor("agent_1"); got != sandboxpolicy.ModeDangerFullAccess {
		t.Fatalf("mode = %q, want danger-full-access (latest wins)", got)
	}
}

func TestSetModeUnknownRejected(t *testing.T) {
	_, p := newPolicy(t)
	if err := p.SetMode("agent_1", "nope"); err == nil {
		t.Fatal("unknown mode must be rejected")
	}
}

func TestAllowedChecks(t *testing.T) {
	if sandboxpolicy.AllowedWrite(sandboxpolicy.ModeReadOnly) ||
		sandboxpolicy.AllowedCommand(sandboxpolicy.ModeReadOnly) {
		t.Fatal("read-only must deny writes and commands")
	}
	if !sandboxpolicy.AllowedWrite(sandboxpolicy.ModeWorkspaceWrite) ||
		!sandboxpolicy.AllowedCommand(sandboxpolicy.ModeWorkspaceWrite) {
		t.Fatal("workspace-write must allow")
	}
	if !sandboxpolicy.AllowedWrite(sandboxpolicy.ModeDangerFullAccess) ||
		!sandboxpolicy.AllowedCommand(sandboxpolicy.ModeDangerFullAccess) {
		t.Fatal("danger-full-access must allow")
	}
}

// TestOverrideFor: only an explicit sandbox/mode event is an override —
// the deployment default is never reported as one (dsh overrideOf).
func TestOverrideFor(t *testing.T) {
	ctx := cordis.New()
	ss := session.NewStore(ctx)
	p := sandboxpolicy.NewPolicy(ctx, ss)

	if _, ok := p.OverrideFor("missing"); ok {
		t.Fatal("absent session must have no override")
	}
	_ = ss.Prepare("a1", session.PrepareOptions{})
	if _, ok := p.OverrideFor("a1"); ok {
		t.Fatal("session without sandbox/mode must have no override")
	}
	if err := p.SetMode("a1", sandboxpolicy.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	mode, ok := p.OverrideFor("a1")
	if !ok || mode != sandboxpolicy.ModeReadOnly {
		t.Fatalf("override = %q, %v; want read-only, true", mode, ok)
	}
	if p.ModeFor("a1") != sandboxpolicy.ModeReadOnly {
		t.Fatal("ModeFor must fold the override")
	}
	if p.ModeFor("a2") != sandboxpolicy.ModeWorkspaceWrite {
		t.Fatal("ModeFor without an override must stay the deployment default")
	}
}

// TestConfine_NoBackend_ReturnsUnavailable pins the fail-closed contract
// — Policy without a backend must reject every Confine call as
// UnavailableError, never silently pass through.
func TestConfine_NoBackend_ReturnsUnavailable(t *testing.T) {
	_, p := newPolicy(t)
	_, err := p.Confine(sandbox.ConfineRequest{
		Argv:      []string{"echo", "hi"},
		Mode:      sandboxpolicy.ModeWorkspaceWrite,
		Workspace: "/tmp",
	})
	if err == nil {
		t.Fatal("Confine without backend must fail")
	}
	var ue *sandbox.UnavailableError
	if !asError(err, &ue) {
		t.Fatalf("expected UnavailableError, got %T: %v", err, err)
	}
	if ue.Mode != sandboxpolicy.ModeWorkspaceWrite {
		t.Fatalf("UnavailableError.Mode = %q, want workspace-write", ue.Mode)
	}
	if !strings.Contains(err.Error(), "no sandbox backend is usable") {
		t.Fatalf("error message should match dsh verbatim; got %q", err.Error())
	}
}

// TestConfine_WithBackend_RoutesThrough pins that SetConfineBackend
// installs the backend and Confine dispatches to it.
func TestConfine_WithBackend_RoutesThrough(t *testing.T) {
	_, p := newPolicy(t)
	be := &fakeBackend{
		available: true,
		resp: sandbox.ConfineResponse{
			Wrapped:     []string{"runner", "wrapped"},
			Enforcement: "full",
		},
	}
	p.SetConfineBackend(be)

	out, err := p.Confine(sandbox.ConfineRequest{
		Argv:      []string{"echo", "hi"},
		Mode:      sandboxpolicy.ModeWorkspaceWrite,
		Workspace: "/tmp",
	})
	if err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if len(out.Wrapped) != 2 || out.Wrapped[0] != "runner" {
		t.Fatalf("wrapped argv = %#v", out.Wrapped)
	}
	if out.Enforcement != "full" {
		t.Fatalf("enforcement = %q, want full", out.Enforcement)
	}
	if len(be.calls) != 1 || be.calls[0].Workspace != "/tmp" {
		t.Fatalf("backend calls = %#v", be.calls)
	}
}

// TestConfine_BackendUnavailable_FailsClosed verifies that a backend
// reporting Available()==false also fails closed.
func TestConfine_BackendUnavailable_FailsClosed(t *testing.T) {
	_, p := newPolicy(t)
	p.SetConfineBackend(&fakeBackend{available: false})
	_, err := p.Confine(sandbox.ConfineRequest{
		Argv: []string{"echo"},
		Mode: sandboxpolicy.ModeWorkspaceWrite,
	})
	var ue *sandbox.UnavailableError
	if !asError(err, &ue) {
		t.Fatalf("expected UnavailableError, got %v", err)
	}
}

// asError is a tiny errors.As shim that returns false on a wrong target
// type — Go 1.20+ has errors.As but the helper keeps test boilerplate
// short.
func asError(err error, target any) bool {
	type asTarget interface{ As(any) bool }
	if e, ok := err.(asTarget); ok {
		return e.As(target)
	}
	// Fall back to type switch.
	switch t := target.(type) {
	case **sandbox.UnavailableError:
		if v, ok := err.(*sandbox.UnavailableError); ok {
			*t = v
			return true
		}
	}
	return false
}
