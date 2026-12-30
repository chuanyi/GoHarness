package terminalcontroller

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
)

// TestResolveCwdFallsBackToPersistedHeaderForNotYetLiveSession pins the
// 2026-09-25 sidebar-terminal fix: reopening an old (restarted-process)
// Session and immediately clicking "新建终端" in the side panel does not
// make that Session's agent live — agents.AgentRegistry.Get only
// resolves *live* agents (core/agent/agent.go:807-813). Before this fix
// that miss fell straight through to sandboxPolicy.WorkspaceRoot() (or
// the harness process cwd), landing every new terminal on a
// not-yet-materialized old session in the wrong directory. resolveCwd
// must now recover the real cwd from the persisted header (read
// directly off disk, no full log replay) without forcing
// materialization.
func TestResolveCwdFallsBackToPersistedHeaderForNotYetLiveSession(t *testing.T) {
	ctx := cordis.New()
	dir := t.TempDir()
	pst := persistence.NewStore(ctx, dir)

	sess := session.NewStore(ctx).Prepare("old-session", session.PrepareOptions{
		Cwd: "E:/workspace/old-session",
	})
	if err := pst.Create(sess); err != nil {
		t.Fatal(err)
	}

	c := newController(ctx, nil, agent.NewRegistry(ctx), nil, pst)
	got := c.resolveCwd("old-session")
	if got != "E:/workspace/old-session" {
		t.Fatalf("resolveCwd = %q, want the persisted session header cwd", got)
	}
}

// TestResolveCwdPrefersLiveAgentOverPersistedHeader ensures a live
// agent's Session header always wins — the persisted header is only a
// fallback for a not-yet-materialized session, never an override.
func TestResolveCwdPrefersLiveAgentOverPersistedHeader(t *testing.T) {
	ctx := cordis.New()
	dir := t.TempDir()
	pst := persistence.NewStore(ctx, dir)

	persistedSess := session.NewStore(ctx).Prepare("s1", session.PrepareOptions{
		Cwd: "E:/stale/persisted-cwd",
	})
	if err := pst.Create(persistedSess); err != nil {
		t.Fatal(err)
	}

	liveSess := session.FromLog(session.Header{ID: "s1", Cwd: "E:/live/current-cwd"}, nil)
	registry := agent.NewRegistry(ctx)
	registry.RegisterForTest("s1", &fakeCwdAgent{sess: liveSess})

	c := newController(ctx, nil, registry, nil, pst)
	got := c.resolveCwd("s1")
	if got != "E:/live/current-cwd" {
		t.Fatalf("resolveCwd = %q, want the live agent's session cwd", got)
	}
}

// fakeCwdAgent is a minimal agent.Agent stub exposing only Session().
type fakeCwdAgent struct {
	agent.Agent
	sess *session.Session
}

func (a *fakeCwdAgent) Session() *session.Session { return a.sess }
