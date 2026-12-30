// Package subagentacp: provider registration glue (dsh subagent-acp/src/index.ts
// AcpProvider class).
package subagentacp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gocordis/cordis"

	"go-harness/core/subagent"
	"go-harness/host/subprocess"
)

// newAcpProvider builds the provider that the subagents runtime registers.
// It is package-internal: the constructor wires ctx + config; the methods
// are defined alongside so future tests can construct directly.
func newAcpProvider(ctx *cordis.Context, cfg Config) *acpProvider {
	return &acpProvider{name: cfg.ProviderName, ctx: ctx, config: cfg}
}

// acpProvider implements subagent.Provider for the ACP backend. It
// advertises NO start-time capabilities and does NOT inherit the parent
// conversation: an out-of-process ACP child starts in its own process
// with its own cwd, model, and tools.
//
// dsh parity: dsh SubagentCapabilities{agentOptions:false, outputSchema:false,
// depthLimit:false, toolFilter:false, persona:false}; the service rejects
// any Start request that needs one of these. The Go Capabilities struct
// currently lacks an AgentOptions bool — a model-selected subagent route
// can still pass through (go-harness cannot refuse it) but the ACP backend
// is structurally incapable of honoring agentOptions either way.
type acpProvider struct {
	name   string
	ctx    *cordis.Context
	config Config
}

// Name returns the registry name (dsh providerName, default "acp").
func (p *acpProvider) Name() string { return p.name }

// Capabilities advertises every flag as false (dsh parity).
func (p *acpProvider) Capabilities() subagent.Capabilities {
	return subagent.Capabilities{
		OutputSchema: false,
		DepthLimit:   false,
		ToolFilter:   false,
		Persona:      false,
	}
}

// InheritsParentContext reports false: the ACP child starts in its own
// process with no parent conversation context.
func (p *acpProvider) InheritsParentContext() bool { return false }

// Start establishes a one-shot child ACP run.
//
// The full implementation lives in run.go. P0 returned a stub failure so
// misconfigured deployments surfaced loudly; P1 wires the real spawn via
// the subprocess seam and drives one ACP session per request.
func (p *acpProvider) Start(req *subagent.ResolvedStartRequest) (*subagent.Run, error) {
	if req == nil || req.Signal == nil {
		return nil, errors.New("subagent-acp: Start called with nil request")
	}
	if err := req.Signal.Err(); err != nil {
		return nil, errAbortedBeforeStart
	}
	cwd, err := resolveCwd(p.config.Cwd, req)
	if err != nil {
		return nil, err
	}
	spec := AcpRunSpec{
		Command:           p.config.Command,
		Args:              p.config.Args,
		Cwd:               cwd,
		Permission:        p.config.Permission,
		Env:               p.config.Env,
		DisposeEofGraceMs: p.config.DisposeEofGraceMs,
		DisposeGraceMs:    p.config.DisposeGraceMs,
		Spawn:             spawnFromSubprocess(p.subprocess()),
		OnError: func(err error, stopReason string) {
			p.ctx.Logger().Warn("subagent-acp child run failed",
				"provider", p.name, "stopReason", stopReason, "error", err.Error())
		},
	}
	return startAcpRun(req, spec)
}

// subprocess returns the ctx subprocess runtime. Production wiring only;
// tests inject a fake spawn directly through AcpRunSpec.Spawn.
func (p *acpProvider) subprocess() subprocess.Runtime {
	r, ok := cordis.GetAs[subprocess.Runtime](p.ctx, "subprocess")
	if !ok {
		return nil
	}
	return r
}

// errAbortedBeforeStart signals that the caller's signal had already
// fired by the time the provider observed it. dsh parity: the seam
// contract requires the provider to reject Start when signal is
// pre-aborted, before any setup work runs.
var errAbortedBeforeStart = errors.New("subagent request was aborted before the ACP child started")

// resolveCwd resolves the child's working directory: deployment override
// when configured (validated at load), else the parent session's workspace
// (validated here — its earliest resolvable point). dsh parity: failing
// loud at this layer prevents the silent fallback that would bind the
// child to the server's launch directory.
//
// One server process serves many sessions, each with its own cwd; an
// absent configured cwd + an absent parent cwd must error.
func resolveCwd(configured string, req *subagent.ResolvedStartRequest) (string, error) {
	if configured != "" {
		return configured, nil
	}
	if req == nil || req.Parent == nil {
		return "", fmt.Errorf("subagent-acp: no working directory for the child — configure cwd or delegate from a parent session that has one")
	}
	parentCwd := req.Parent.Session().Header().Cwd
	if parentCwd == "" {
		return "", fmt.Errorf("subagent-acp: parent session has no cwd — configure cwd explicitly")
	}
	return assertUsableCwdImplReal("parent session cwd", parentCwd)
}

// assertUsableCwd validates that path is an absolute, existing directory
// with X_OK. dsh parity: statSync.isDirectory() AND accessSync(path, X_OK).
func assertUsableCwdImplReal(label, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("subagent-acp: %s must be absolute: %s", label, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("subagent-acp: %s is not accessible: %w", label, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("subagent-acp: %s is not a directory: %s", label, path)
	}
	if err := unixAccessX(path); err != nil {
		return "", fmt.Errorf("subagent-acp: %s is not executable (X_OK): %w", label, err)
	}
	return path, nil
}
