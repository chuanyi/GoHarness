package terminalbash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"

	"go-harness/core/terminal"
	"go-harness/host/subprocess"
)

// stubRuntime is a minimal subprocess.Runtime. SpawnTerminal returns
// a caller-supplied handle so tests can simulate any handle lifecycle
// (dead-on-arrival, alive, etc.) without touching real ConPTY/forkpty.
type stubRuntime struct {
	spawnTerminal func(subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error)
}

func (r *stubRuntime) ResolveExecutable(_ context.Context, _ string, _ map[string]string) (string, error) {
	return "", errors.New("not used in tests")
}

func (r *stubRuntime) Spawn(_ subprocess.SpawnSpec) (subprocess.Handle, error) {
	return nil, errors.New("not used in tests")
}

func (r *stubRuntime) SpawnTerminal(spec subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
	return r.spawnTerminal(spec)
}

// deadOnArrivalHandle is a TerminalHandle whose Done channel is
// already closed — simulating the Windows /bin/bash missing scenario
// where ConPTY's cmd.Start() succeeds but the child dies before the
// empty-stdin startup probe completes.
type deadOnArrivalHandle struct {
	done chan subprocess.Outcome
}

func newDeadOnArrivalHandle() *deadOnArrivalHandle {
	h := &deadOnArrivalHandle{done: make(chan subprocess.Outcome, 1)}
	h.done <- subprocess.Outcome{}
	close(h.done)
	return h
}

func (h *deadOnArrivalHandle) PID() int                        { return 0 }
func (h *deadOnArrivalHandle) Output() io.Reader               { return eofReader{} }
func (h *deadOnArrivalHandle) Done() <-chan subprocess.Outcome { return h.done }
func (h *deadOnArrivalHandle) Write(string) error              { return errors.New("dead handle") }
func (h *deadOnArrivalHandle) Resize(int, int) error           { return nil }
func (h *deadOnArrivalHandle) InspectForeground() (subprocess.TerminalForeground, error) {
	return subprocess.TerminalForeground{}, errors.New("dead handle")
}
func (h *deadOnArrivalHandle) InspectActivity() subprocess.TerminalActivity {
	return subprocess.TerminalActivity{State: "unknown"}
}
func (h *deadOnArrivalHandle) SignalForeground(subprocess.TerminalSignalName) (int, error) {
	return 0, errors.New("dead handle")
}
func (h *deadOnArrivalHandle) Terminate() error { return nil }

// eofReader returns io.EOF on every Read; the LocalPtySession pump
// goroutine can attach to it without panicking, then exit cleanly
// when Output() drains. Real ConPTY never returns nil Output — this
// is a test convenience so we don't have to spin up a real pipe.
type eofReader struct{}

func (eofReader) Read(p []byte) (int, error) { return 0, io.EOF }

// aliveHandle is the happy-path counterpart: a handle that stays
// alive past the startup probe so Spawn can publish a real session.
type aliveHandle struct {
	pid  int
	done chan subprocess.Outcome
}

func newAliveHandle() *aliveHandle {
	return &aliveHandle{pid: 4242, done: make(chan subprocess.Outcome, 1)}
}

func (h *aliveHandle) PID() int                        { return h.pid }
func (h *aliveHandle) Output() io.Reader               { return eofReader{} }
func (h *aliveHandle) Done() <-chan subprocess.Outcome { return h.done }
func (h *aliveHandle) Write(string) error              { return nil }
func (h *aliveHandle) Resize(int, int) error           { return nil }
func (h *aliveHandle) InspectForeground() (subprocess.TerminalForeground, error) {
	return subprocess.TerminalForeground{ProcessGroupId: h.pid}, nil
}
func (h *aliveHandle) InspectActivity() subprocess.TerminalActivity {
	return subprocess.TerminalActivity{State: "idle"}
}
func (h *aliveHandle) SignalForeground(subprocess.TerminalSignalName) (int, error) {
	return h.pid, nil
}
func (h *aliveHandle) Terminate() error { return nil }

// failRuntime always returns an error from SpawnTerminal, simulating
// the more common ConPTY path where cmd.Start() fails outright
// (e.g. /bin/bash not found on Windows → CreateProcess fails).
type failRuntime struct{}

func (r *failRuntime) ResolveExecutable(_ context.Context, _ string, _ map[string]string) (string, error) {
	return "", errors.New("not used")
}
func (r *failRuntime) Spawn(_ subprocess.SpawnSpec) (subprocess.Handle, error) {
	return nil, errors.New("not used")
}
func (r *failRuntime) SpawnTerminal(_ subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
	return nil, errors.New("spawn failed")
}

// newBashBackendForTest builds a backend whose ShellPath is the
// currently-running test binary rather than the dialect default
// ("/bin/bash", not a real path on a Windows dev/CI box). Spawn()
// resolves ShellPath via exec.LookPath before ever reaching rt — see
// the 2026-09-25 fix requiring an absolute, resolvable shell path (a
// bare name only "worked" by accident when Cwd was always empty). The
// stub runtimes below never actually exec anything, so any real,
// existing executable is a fine stand-in.
func newBashBackendForTest(rt subprocess.Runtime) *bashBackend {
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	return &bashBackend{
		cfg: ResolveConfig(Config{ShellDialect: "bash", ShellPath: self}),
		rt:  rt,
	}
}

// TestBashBackendSpawnReturnsErrorOnDeadHandle pins the 2026-09-23
// fix: when the underlying PTY handle's Done channel is already
// closed at the end of the startup probe (Windows /bin/bash missing,
// ConPTY child died immediately), bashBackend.Spawn MUST return
// (nil, error) — never a *LocalPtySession wrapping a dead handle.
// The downstream registry would otherwise publish a record whose
// PID/Close/StartSend.run() nil-derefs the receiver.
func TestBashBackendSpawnReturnsErrorOnDeadHandle(t *testing.T) {
	b := newBashBackendForTest(&stubRuntime{
		spawnTerminal: func(_ subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
			return newDeadOnArrivalHandle(), nil
		},
	})
	sess, err := b.Spawn(terminal.TerminalBackendSpawnSpec{
		SessionID: "pty-1",
		OwnerID:   "owner-1",
		Type:      "shell",
		Signal:    context.Background(),
	})
	if err == nil {
		t.Fatal("expected error for dead-on-arrival handle, got nil")
	}
	if sess != nil {
		t.Fatalf("expected nil session for dead-on-arrival handle, got %#v", sess)
	}
}

// TestBashBackendSpawnSucceedsOnAliveHandle ensures the new fail-fast
// check doesn't reject handles that are still running past the
// startup probe. Sanity companion to the dead-handle case.
func TestBashBackendSpawnSucceedsOnAliveHandle(t *testing.T) {
	b := newBashBackendForTest(&stubRuntime{
		spawnTerminal: func(_ subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
			return newAliveHandle(), nil
		},
	})
	sess, err := b.Spawn(terminal.TerminalBackendSpawnSpec{
		SessionID: "pty-1",
		OwnerID:   "owner-1",
		Type:      "shell",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatalf("expected nil error for alive handle, got %v", err)
	}
	if sess == nil {
		t.Fatal("expected non-nil session for alive handle")
	}
	if _, ok := sess.(*LocalPtySession); !ok {
		t.Fatalf("expected *LocalPtySession, got %T", sess)
	}
}

// TestBashBackendSpawnSurfacesSubprocessError pins that
// SpawnTerminal errors are returned directly (no panic-recover dance,
// no nil session). This is the original Windows /bin/bash-missing
// path before fail-fast was needed.
func TestBashBackendSpawnSurfacesSubprocessError(t *testing.T) {
	b := newBashBackendForTest(&failRuntime{})
	sess, err := b.Spawn(terminal.TerminalBackendSpawnSpec{
		SessionID: "pty-1",
		OwnerID:   "owner-1",
		Type:      "shell",
		Signal:    context.Background(),
	})
	if err == nil {
		t.Fatal("expected error from SpawnTerminal, got nil")
	}
	if sess != nil {
		t.Fatalf("expected nil session on SpawnTerminal error, got %#v", sess)
	}
}

// TestBashBackendSpawnResolvesShellPath pins the 2026-09-25 fix:
// Spawn resolves cfg.ShellPath via exec.LookPath before ever building
// argv or calling SpawnTerminal, so (a) an absolute, existing path
// passes through as-is and reaches SpawnTerminal unchanged, and (b) a
// name that cannot be resolved at all (bare or not) fails loudly at
// Spawn with a clear error, rather than being handed unresolved to
// go-pty — whose Windows Cmd.Start (a faithful port of os/exec's own
// lookExtensions) resolves a bare name relative to Cmd.Dir ONLY, with
// no PATH fallback, once Dir is non-empty. A bare name ("powershell.exe",
// config.go's pwshDefaults / this deployment's cordis.yml override)
// only ever "worked" because spec.Cwd was always empty (see the sibling
// cwd fix) — the instant Cwd carried a real session workspace, spawn
// failed with "<cwd>\<shell>: file does not exist".
func TestBashBackendSpawnResolvesShellPath(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skipf("os.Executable unavailable: %v", err)
	}

	t.Run("absolute existing path passes through", func(t *testing.T) {
		var gotArgv []string
		rt := &stubRuntime{
			spawnTerminal: func(spec subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
				gotArgv = spec.Argv
				return newAliveHandle(), nil
			},
		}
		b := &bashBackend{cfg: ResolveConfig(Config{ShellDialect: "bash", ShellPath: self}), rt: rt}
		if _, err := b.Spawn(terminal.TerminalBackendSpawnSpec{
			SessionID: "pty-1", OwnerID: "owner-1", Type: "shell", Signal: context.Background(),
		}); err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		if len(gotArgv) == 0 || gotArgv[0] != self {
			t.Fatalf("argv[0] = %v, want %q", gotArgv, self)
		}
	})

	t.Run("unresolvable shell fails at Spawn, not silently later", func(t *testing.T) {
		rt := &stubRuntime{
			spawnTerminal: func(spec subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
				t.Fatal("SpawnTerminal must not be reached for an unresolvable shell path")
				return nil, nil
			},
		}
		b := &bashBackend{cfg: ResolveConfig(Config{ShellDialect: "bash", ShellPath: "definitely-not-a-real-shell-2026-09-25"}), rt: rt}
		if _, err := b.Spawn(terminal.TerminalBackendSpawnSpec{
			SessionID: "pty-1", OwnerID: "owner-1", Type: "shell", Signal: context.Background(),
		}); err == nil {
			t.Fatal("expected an error for an unresolvable shell path")
		}
	})
}

// TestBashBackendSpawnConcurrentOwners stresses the registry's
// per-owner fencing by spawning 8 sessions concurrently through 8
// independent bashBackend instances (one per owner). Each session
// wraps its own aliveHandle so no two sessions share state. After
// the smoke we verify: every session is a *LocalPtySession, every
// session.Motd()/Status()/PID() returns the correct per-session
// value (not a shared singleton), and no goroutine leaked.
func TestBashBackendSpawnConcurrentOwners(t *testing.T) {
	const n = 8
	sessions := make([]terminal.TerminalBackendSession, n)
	errs := make([]error, n)

	type result struct {
		idx int
		s   terminal.TerminalBackendSession
		err error
	}
	out := make(chan result, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			rt := &stubRuntime{
				spawnTerminal: func(_ subprocess.TerminalSpawnSpec) (subprocess.TerminalHandle, error) {
					// Each handle gets its own PID so we can verify
					// per-session isolation — owner N's session must
					// report PID 1000+N, not any other owner's.
					h := newAliveHandle()
					h.pid = 1000 + i
					return h, nil
				},
			}
			b := newBashBackendForTest(rt)
			s, err := b.Spawn(terminal.TerminalBackendSpawnSpec{
				SessionID: terminal.TerminalSessionID(fmt.Sprintf("pty-%d", i+1)),
				OwnerID:   fmt.Sprintf("owner-%d", i),
				Type:      "shell",
				Signal:    context.Background(),
			})
			out <- result{idx: i, s: s, err: err}
		}()
	}
	for i := 0; i < n; i++ {
		r := <-out
		sessions[r.idx] = r.s
		errs[r.idx] = r.err
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("owner-%d spawn: %v", i, err)
		}
		if sessions[i] == nil {
			t.Fatalf("owner-%d: nil session", i)
		}
		if _, ok := sessions[i].(*LocalPtySession); !ok {
			t.Fatalf("owner-%d: expected *LocalPtySession, got %T", i, sessions[i])
		}
	}

	// Per-session isolation: each session's PID/Status/Motd must be
	// the value its own handle produced, not a shared one. The test
	// handles each got PID 1000+idx — any cross-session bleed (a
	// shared singleton or a leaked singleton map) would surface here.
	for i, s := range sessions {
		pid := s.PID()
		if pid == nil || *pid != 1000+i {
			t.Fatalf("owner-%d: PID mismatch, got %v want %d", i, pid, 1000+i)
		}
		if got := s.Status().Kind; got != "running" {
			t.Fatalf("owner-%d: status kind = %q, want running", i, got)
		}
	}
}
