// Package bashsandbox is the Go port of @deepseek-ai/dsh-bash-sandbox:
// the model-facing bash tool that wraps the local shell executor
// (core/shell ShellExec) with the sandbox Policy seam. This is the
// single point where bash delegation enters confinement — every other
// consumer of the shell runtime (pwsh-sandbox in Phase 12d, future
// acp-sandbox, etc.) goes through the same shape.
//
// Plugin contract: Inject ["shell", "sandboxPolicy"]. The Apply body
// fetches both, then calls RegisterBashTool. If either is missing, the
// plugin logs a warning and returns nil — bash tool is then absent
// from the tools runtime. This mirrors the dsh "optional sandbox
// policy" graceful degradation: a deployment without a sandboxPolicy
// service simply has no bash tool exposed.
package bashsandbox

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox-policy"
	shellruntime "go-harness/core/shell"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "bash-sandbox"

// Plugin builds the bash-sandbox plugin. Mounts after shell AND after
// sandbox-policy (cordis.yml preserves this order).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"tools", "shell", "sandboxPolicy"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	se, ok := shellGet(ctx)
	if !ok {
		// shell missing — there is no executor to wrap. Log and exit
		// cleanly (dsh: bash tool just doesn't exist).
		ctx.Logger().Info("bash-sandbox: shell service missing; bash tool not registered")
		return nil
	}
	policy, _ := sandboxpolicyGet(ctx) // optional
	timeout := se.Runtime.(*shellruntime.LocalRuntime).DefaultTimeout
	logger := ctx.Logger().With("plugin", "bash-sandbox")
	return RegisterBashTool(ctx, se, timeout, policy, logger)
}

func shellGet(ctx *cordis.Context) (shellruntime.ShellExec, bool) {
	v, ok := cordis.GetAs[*shellruntime.ShellExec](ctx, "shell")
	if !ok {
		return shellruntime.ShellExec{}, false
	}
	return *v, true
}

func sandboxpolicyGet(ctx *cordis.Context) (*sandboxpolicy.Policy, bool) {
	v, ok := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy")
	if !ok {
		return nil, false
	}
	return v, true
}

func init() { loader.Register(LoaderName, Plugin()) }
