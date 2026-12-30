// Package sandboxpolicy is the Go port of @deepseek-ai/dsh-sandbox-policy:
// the single owner of the deployment's sandbox fallbacks plus per-session
// resolution: the file-effect SandboxMode, the workspace-write root, and
// the override kit (the sandbox/mode event, its fold, and its write path).
//
// The confinement seam (ConfineBackend / UnavailableError) lives in
// `core/sandbox`; this package's Confine method on Policy reads whichever
// backend sandbox-local mounted via SetConfineBackend.
//
// Enforcing filesystem, one-shot bash, and terminal backends read the SAME
// resolved policy here. The context describes that policy without
// inventorying capabilities, while each backend retains its own
// enforcement dialect and each tool owns its operation-specific denial
// and escalation guidance.
//
// Modes (dsh sandbox modes):
//
//   - read-only: file writes and command execution are denied;
//   - workspace-write (default): file tools work inside the workspace,
//     commands run in the workspace directory;
//   - danger-full-access: no mode-based restriction (the slice has no
//     deeper confinement yet; approval remains the outer gate).
//
// The mode is durable: it rides the session log as the sandbox/mode event
// (in the dsh session vocabulary), so resume restores it.
package sandboxpolicy

import (
	"encoding/json"
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox"
	"go-harness/core/session"
	"go-harness/util/losslessjson"
)

// ServiceName is the cordis service key (dsh ctx.sandboxPolicy).
const ServiceName = "sandboxPolicy"

// LoaderName is the cordis.yml entry / loader.Register key
// (dsh: 'sandbox-policy').
const LoaderName = "sandbox-policy"

// Modes (dsh sandbox modes).
const (
	ModeReadOnly         = "read-only"
	ModeWorkspaceWrite   = "workspace-write"
	ModeDangerFullAccess = "danger-full-access"
)

// ModeEvent is the sandbox/mode emit (dsh sandbox/mode, fires on every mode
// change). No production subscribers today (verified at split time); only
// the in-package test exercises it.
var ModeEvent = cordis.NewEmitEvent[ModePayload]("sandbox/mode")

// ModePayload is the sandbox/mode payload.
type ModePayload struct {
	AgentID string
	Mode    string
}

// Policy is the ctx service "sandboxPolicy": resolves and mutates the
// per-agent mode, and hosts the process-confinement seam (see Confine +
// SetConfineBackend below). It also exposes the deployment-level
// workspaceRoot fallback used by workspaceFiles.* Remote resolution
// (dsh sandboxPolicy.workspaceRoot): when a session has no header
// cwd, the controller resolves the file path against this root.
type Policy struct {
	ctx *cordis.Context
	ss  *session.Store

	workspaceRoot string

	confineMu sync.Mutex
	confine   sandbox.ConfineBackend
}

// NewPolicy creates the service.
func NewPolicy(ctx *cordis.Context, ss *session.Store) *Policy {
	return &Policy{ctx: ctx, ss: ss}
}

// SetWorkspaceRoot installs the deployment-level workspace root
// (dsh sandboxPolicy.workspaceRoot). The Plugin reads it from the
// cordis config map ("workspaceRoot") at Apply time. Tests that
// build Policy manually (see e.g. core/sandbox-policy/plugin_test.go)
// call this directly.
func (p *Policy) SetWorkspaceRoot(root string) {
	p.workspaceRoot = root
}

// WorkspaceRoot returns the deployment-level workspace root
// (dsh sandboxPolicy.workspaceRoot). Empty string means "no
// fallback configured" — callers (workspaceFiles.list in
// particular) treat an empty root as "no workspace containment
// target".
func (p *Policy) WorkspaceRoot() string {
	return p.workspaceRoot
}

// ModeFor resolves the effective mode: the latest sandbox/mode session
// event, else workspace-write (dsh default policy resolution).
func (p *Policy) ModeFor(agentID string) string {
	if mode, ok := p.OverrideFor(agentID); ok {
		return mode
	}
	return ModeWorkspaceWrite
}

// OverrideFor reads the session's explicit override without applying the
// deployment default (dsh SandboxPolicy.overrideOf): the latest
// sandbox/mode event, absent when the session never set one. The subagent
// seam captures this at the delegation boundary and seeds it onto the
// child's own log with source: 'delegation'.
func (p *Policy) OverrideFor(agentID string) (string, bool) {
	sess, ok := p.ss.Get(agentID)
	if !ok {
		return "", false
	}
	mode := ""
	for _, ev := range sess.Events() {
		if ev.Type != "sandbox/mode" {
			continue
		}
		raw, err := losslessjson.Marshal(ev.Data)
		if err != nil {
			continue
		}
		var m struct {
			Mode string `json:"mode"`
		}
		if json.Unmarshal(raw, &m) == nil && validMode(m.Mode) {
			mode = m.Mode
		}
	}
	if mode == "" {
		return "", false
	}
	return mode, true
}

// SetMode records the durable sandbox/mode event and fires the change event
// (dsh sandbox/mode event contract).
func (p *Policy) SetMode(agentID, mode string) error {
	if !validMode(mode) {
		return fmt.Errorf("sandbox: unknown mode %q", mode)
	}
	sess, ok := p.ss.Get(agentID)
	if !ok {
		return fmt.Errorf("sandbox: session %q not found", agentID)
	}
	sess.Append("sandbox/mode", map[string]any{"mode": mode})
	cordis.Emit(p.ctx, ModeEvent, ModePayload{AgentID: agentID, Mode: mode})
	return nil
}

// AllowedWrite reports whether mode permits file writes.
func AllowedWrite(mode string) bool { return mode != ModeReadOnly }

// AllowedCommand reports whether mode permits command execution.
func AllowedCommand(mode string) bool { return mode != ModeReadOnly }

func validMode(mode string) bool {
	return mode == ModeReadOnly || mode == ModeWorkspaceWrite || mode == ModeDangerFullAccess
}

// Confine wraps one spawn through the installed backend; no backend ⇒
// UnavailableError (never a pass-through). The seam is owned by
// `core/sandbox`; sandbox-local mounts the backend via SetConfineBackend.
func (p *Policy) Confine(req sandbox.ConfineRequest) (sandbox.ConfineResponse, error) {
	p.confineMu.Lock()
	backend := p.confine
	p.confineMu.Unlock()
	if backend == nil || !backend.Available() {
		return sandbox.ConfineResponse{}, &sandbox.UnavailableError{Mode: req.Mode}
	}
	return backend.Confine(req)
}

// SetConfineBackend installs the confinement provider (mounted by the
// platform backend plugin — sandbox-local — at Apply).
func (p *Policy) SetConfineBackend(backend sandbox.ConfineBackend) {
	p.confineMu.Lock()
	p.confine = backend
	p.confineMu.Unlock()
}

// Plugin provides the sandboxPolicy service. It does NOT install any
// confinement backend; sandbox-local's plugin does that via
// SetConfineBackend after sandbox-policy has mounted. The optional
// "workspaceRoot" config field maps to dsh
// sandboxPolicy.workspaceRoot and is consumed by workspace-files
// scope resolution.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"sessions"},
		Apply: func(ctx *cordis.Context, config any) error {
			ss, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("sandbox-policy: sessions service missing")
			}
			p := NewPolicy(ctx, ss)
			if m, ok := config.(map[string]any); ok {
				if r, ok := m["workspaceRoot"].(string); ok && r != "" {
					p.SetWorkspaceRoot(r)
				}
			}
			_, err := ctx.Provide(ServiceName, p, nil)
			return err
		},
	}
}

func init() { loader.Register(LoaderName, Plugin()) }
