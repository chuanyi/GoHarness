package terminalbash

import (
	"fmt"
	"os/exec"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/terminal"
	"go-harness/host/subprocess"
)

// LoaderName is the cordis plugin name (dsh: 'terminal-bash').
const LoaderName = "terminal-bash"

// Plugin returns the bash/pwsh PTY backend plugin. Inject
// dependencies: "terminals" (the registry) and "subprocess"
// (runtime.SpawnTerminal).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"terminals", "subprocess"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, raw any) error {
	cfg := ApplyConfig(ctx, raw)

	rt, ok := subprocessGet(ctx)
	if !ok {
		ctx.Logger().Info("terminal-bash: subprocess runtime missing; backend not registered")
		return nil
	}
	termSvc, ok := terminalsGet(ctx)
	if !ok {
		ctx.Logger().Info("terminal-bash: terminals service missing; backend not registered")
		return nil
	}

	termSvc.RegisterBackend(&bashBackend{
		cfg: cfg,
		rt:  rt,
	})

	ctx.Logger().Info("terminal-bash backend ready",
		"type", cfg.BackendType,
		"dialect", cfg.ShellDialect,
		"shell", cfg.ShellPath,
	)
	return nil
}

// bashBackend implements terminal.TerminalBackend (dsh BashTerminalBackend).
type bashBackend struct {
	cfg Resolved
	rt  subprocess.Runtime
}

func (b *bashBackend) Type() string { return b.cfg.BackendType }

// Spawn creates a new PTY session (dsh BashTerminalBackend.spawn).
// Pre-aborts on the registry signal; otherwise spawns the shell
// with the dialect-specific argv/env and returns the live session.
//
// Fail-fast on shell-already-exited: if the underlying PTY handle's
// done channel is already closed by the time startup probe completes
// (Windows /bin/bash missing; argv points at a non-existent file;
// ConPTY child process exits before bash can read the empty stdin),
// return (nil, error) instead of publishing a "live" session whose
// internal handle is dead — the registry would then forward calls
// to PID/Close/StartSend that nil-deref on the dead process.
//
// Note: this is a defense-in-depth complement to the registry's
// typed-nil interface guard. bashBackend.Spawn never returns a
// typed-nil TerminalBackendSession (NewLocalPtySession returns a
// concrete non-nil *LocalPtySession), but it can return a session
// wrapping a dead handle. The two error paths converge on the same
// registry NO_SESSION failure so the wire-layer contract is stable.
func (b *bashBackend) Spawn(spec terminal.TerminalBackendSpawnSpec) (terminal.TerminalBackendSession, error) {
	if spec.Signal != nil {
		if err := spec.Signal.Err(); err != nil {
			return nil, err
		}
	}

	// Resolve to an absolute path before spawning — go-pty's Windows
	// Cmd.Start (cmd_windows.go lookExtensions, a faithful port of
	// os/exec's own internal helper) treats a BARE executable name
	// (no path separators) as relative to Cmd.Dir ONLY once Dir is
	// non-empty, and never falls back to searching PATH if it isn't
	// found there. b.cfg.ShellPath is configured as a bare name
	// ("powershell.exe", "pwsh.exe" — see config.go's pwshDefaults) and
	// this only ever "worked" because spec.Cwd was empty (see the cwd
	// fix above and in core/tool-terminal/plugin.go) — Dir="" skips the
	// relative check entirely and LookPath runs normally. The instant
	// spec.Cwd started carrying the session's real workspace, spawns
	// failed with e.g. `"<session-cwd>\powershell.exe": file does not
	// exist` (found 2026-09-25, immediately after fixing the cwd bug —
	// a second bug the first one had been masking). Resolving here
	// mirrors host/typert/controllers/terminal-controller's own
	// discoverShells(), which already always returns absolute paths for
	// exactly this reason.
	shellPath, err := exec.LookPath(b.cfg.ShellPath)
	if err != nil {
		return nil, fmt.Errorf("terminal-bash: shell %q not found: %w", b.cfg.ShellPath, err)
	}
	argv := append([]string{shellPath}, b.cfg.ShellArgs...)
	// spec.Cwd is resolved by the caller (core/tool-terminal's
	// terminal_open falls back to the session header's cwd — see its
	// Execute — when the model doesn't pass one explicitly). An empty
	// cwd here reaches os/exec as an empty Dir, which inherits the
	// CALLING PROCESS's cwd (the go-harness server binary's own
	// directory), not any notion of a session workspace — this backend
	// has no session reference to fall back to on its own.
	cwd := spec.Cwd

	env := ChildEnv(spec.OwnerID, string(spec.SessionID), b.cfg.ShellDialect)
	h, err := b.rt.SpawnTerminal(subprocess.TerminalSpawnSpec{
		Argv:         argv,
		Cwd:          cwd,
		Env:          env,
		Rows:         b.cfg.Rows,
		Cols:         b.cfg.Cols,
		TerminalType: "dumb",
		GraceMs:      b.cfg.DisposeGraceMs,
		Signal:       spec.Signal,
	})
	if err != nil {
		return nil, fmt.Errorf("terminal-bash: spawn pty: %w", err)
	}

	sess := NewLocalPtySession(b.cfg, h)
	if b.cfg.ShellDialect != "pwsh" {
		op := sess.StartSend(terminal.TerminalSendRequest{
			Text:   "",
			Submit: false,
			Signal: spec.Signal,
		})
		select {
		case <-op.Done():
		case <-spec.Signal.Done():
			_ = sess.Close("PTY startup aborted")
			return nil, spec.Signal.Err()
		}
	}

	// Fail-fast on shell-already-exited: probe h.Done() non-blocking.
	// If closed, the child died during the startup probe (e.g. Windows
	// /bin/bash missing, ConPTY child exited immediately). Close the
	// session to release its goroutines + handle, then return (nil, error)
	// so the registry surfaces NO_SESSION to the tool layer instead of
	// publishing a record whose methods will nil-deref on the dead
	// handle. Race window: the channel may close *after* this check —
	// waitForExit goroutine then transitions sess.Status() to "exited"
	// and the registry's buildSpawnResult reflects that fact.
	select {
	case <-h.Done():
		_ = sess.Close("PTY died during startup")
		return nil, fmt.Errorf("terminal-bash: shell exited before startup probe completed")
	default:
	}

	sess.mu.Lock()
	sess.motd = firstLines(sess.scroll, 256*1024)
	sess.mu.Unlock()
	return sess, nil
}

// firstLines returns up to maxBytes of the head of scrollback for use
// as the spawn motd. dsh uses the LocalPtySession's internal
// viewport; we read scrollback up to a cap.
func firstLines(scroll *BoundedBuffer, maxBytes int) string {
	text, _ := scroll.Snapshot()
	if len(text) <= maxBytes {
		return text
	}
	out := text[:maxBytes]
	for i := len(out) - 1; i > 0; i-- {
		if out[i] == '\n' {
			return out[:i]
		}
	}
	return out
}

// --- service getters ---

func subprocessGet(ctx *cordis.Context) (subprocess.Runtime, bool) {
	return cordis.GetAs[subprocess.Runtime](ctx, subprocess.ServiceName)
}

func terminalsGet(ctx *cordis.Context) (*terminal.TerminalSessionService, bool) {
	return cordis.GetAs[*terminal.TerminalSessionService](ctx, terminal.ServiceName)
}

func init() { loader.Register(LoaderName, Plugin()) }
