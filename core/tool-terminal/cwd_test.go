package toolterminal

import (
	"context"
	"testing"

	"go-harness/core/session"
	"go-harness/core/terminal"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// stubCwdBackend is a minimal terminal.TerminalBackend that only
// records the Cwd it was spawned with — enough to pin terminal_open's
// cwd fallback without needing a real PTY.
type stubCwdBackend struct {
	lastCwd string
}

func (b *stubCwdBackend) Type() string { return "shell" }

func (b *stubCwdBackend) Spawn(spec terminal.TerminalBackendSpawnSpec) (terminal.TerminalBackendSession, error) {
	b.lastCwd = spec.Cwd
	return &stubCwdSession{id: spec.SessionID}, nil
}

type stubCwdSession struct{ id terminal.TerminalSessionID }

func (s *stubCwdSession) Motd() string                           { return "" }
func (s *stubCwdSession) PID() *int                              { return nil }
func (s *stubCwdSession) Status() terminal.TerminalSessionStatus { return terminal.RunningStatus() }
func (s *stubCwdSession) StartSend(terminal.TerminalSendRequest) terminal.TerminalSendOperation {
	return nil
}
func (s *stubCwdSession) Read(terminal.TerminalReadRequest) terminal.TerminalReadResult {
	return terminal.TerminalReadResult{}
}
func (s *stubCwdSession) Signal(terminal.TerminalSignal) terminal.TerminalSignalResult {
	return terminal.TerminalSignalResult{}
}
func (s *stubCwdSession) Close(string) error { return nil }

// TestTerminalOpenFallsBackToSessionCwd pins the 2026-09-25 fix: a
// terminal_open call with no explicit "cwd" argument must default to
// the calling session's own working directory, not leave it empty.
// An empty terminal.TerminalBackendSpawnSpec.Cwd reaches os/exec as an
// empty Dir, which inherits the go-harness SERVER PROCESS's own cwd —
// found via a real session transcript where a spawned shell's prompt
// showed the go-harness repo path instead of the session's workspace.
func TestTerminalOpenFallsBackToSessionCwd(t *testing.T) {
	svc := terminal.NewTerminalSessionServiceForTest()
	backend := &stubCwdBackend{}
	svc.RegisterBackend(backend)

	pt := &pluginState{terminals: svc, maxResultBytes: 4096}
	sess := session.FromLog(session.Header{ID: "s1", Cwd: "/workspace/my-session"}, nil)

	args := losslessjson.MustUnmarshal([]byte(`{"type":"shell"}`))
	_, err := pt.openTool().Execute(context.Background(), args, tools.RunContext{AgentID: "agent-1", Session: sess})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if backend.lastCwd != "/workspace/my-session" {
		t.Fatalf("spawned cwd = %q, want session header cwd", backend.lastCwd)
	}
}

// TestTerminalOpenExplicitCwdWins ensures an explicit "cwd" argument
// is never overridden by the session fallback.
func TestTerminalOpenExplicitCwdWins(t *testing.T) {
	svc := terminal.NewTerminalSessionServiceForTest()
	backend := &stubCwdBackend{}
	svc.RegisterBackend(backend)

	pt := &pluginState{terminals: svc, maxResultBytes: 4096}
	sess := session.FromLog(session.Header{ID: "s1", Cwd: "/workspace/my-session"}, nil)

	args := losslessjson.MustUnmarshal([]byte(`{"type":"shell","cwd":"/explicit/dir"}`))
	_, err := pt.openTool().Execute(context.Background(), args, tools.RunContext{AgentID: "agent-1", Session: sess})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if backend.lastCwd != "/explicit/dir" {
		t.Fatalf("spawned cwd = %q, want the explicit argument", backend.lastCwd)
	}
}
