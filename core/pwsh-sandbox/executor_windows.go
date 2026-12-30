//go:build windows

package pwsandbox

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	bashsandbox "go-harness/core/bash-sandbox"
	"go-harness/core/sandbox-policy"
	shellruntime "go-harness/core/shell"
)

// Plugin returns the real pwsh-sandbox plugin on Windows.
func Plugin() *cordis.Plugin { return pluginFactory() }

func init() { loader.Register(LoaderName, Plugin()) }

// PowerShell sandbox tool (dsh pwsh-sandbox). Same shape as bash-sandbox:
// the model-facing `pwsh` tool wraps the local shell runtime and routes
// non-danger-full-access calls through the sandbox Policy seam.
//
// Detection of pwsh/powershell binaries happens at the parent
// core/shell plugin (it owns shell detection and chooses which shell to
// surface as `pwsh`). This plugin only registers the tool against an
// already-built ShellExec whose Kind == ShellPwsh; if no pwsh is
// detected, no shell service surfaces pwsh, and the plugin has no
// work to do.

// pluginFactory returns the real pwsh-sandbox plugin on Windows.
func pluginFactory() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"tools", "shell", "sandboxPolicy"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	se, ok := shellGet(ctx)
	if !ok {
		ctx.Logger().Info("pwsh-sandbox: shell service missing; pwsh tool not registered")
		return nil
	}
	if se.Shell.Kind != shellruntime.ShellPwsh {
		// Runtime carries a non-pwsh shell (e.g. bash on Windows);
		// nothing for pwsh-sandbox to do.
		ctx.Logger().Info("pwsh-sandbox: runtime shell is not pwsh; pwsh tool not registered",
			"shellKind", string(se.Shell.Kind))
		return nil
	}
	policy, _ := sandboxpolicyGet(ctx)
	timeout := se.Runtime.(*shellruntime.LocalRuntime).DefaultTimeout
	logger := ctx.Logger().With("plugin", "pwsh-sandbox")
	return RegisterPwshTool(ctx, se, timeout, policy, logger)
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

// RegisterPwshTool registers the pwsh tool on the runtime, scoped to
// the plugin fiber's lifetime (dsh tool-pwsh 0.1.7 over the shared
// shell.RegisterShellTool: job-backed foreground, run_in_background,
// timeout promotion). The UTF-8 console prefix is prepended at spawn so
// the job label and card keep the model's command.
func RegisterPwshTool(ctx *cordis.Context, se shellruntime.ShellExec, _ time.Duration,
	policy *sandboxpolicy.Policy, _ *slog.Logger) error {
	description := fmt.Sprintf(
		"Execute a PowerShell command (`%s %s`) on Windows and return its stdout/stderr. "+
			"Each call runs in a fresh process with -NoProfile -NonInteractive; pass `workdir` instead of using Set-Location. "+
			"stdout/stderr are forced to UTF-8. Managed `$env:DSH_*` variables expose current harness environment facts. "+
			"Long output is truncated to its tail; the full output is saved to a file whose path is reported when available.",
		se.Shell.Name, strings.Join(append(append([]string{}, se.Shell.Extras...), se.Shell.Arg), " "),
	)
	return shellruntime.RegisterShellTool(ctx, shellruntime.ToolSpec{
		Name:                  "pwsh",
		Description:           description,
		Exec:                  se,
		Policy:                policy,
		CommandPrefix:         shellruntime.PwshEncodingPrefix(),
		DshEnv:                bashsandbox.DshEnvCollector(ctx),
		EnableRunInBackground: true,
		PromoteOnTimeout:      true,
		SectionName:           "tool:pwsh",
		SectionText:           "Check the [exit code: N] marker on every pwsh result; investigate failures before moving on.",
	})
}
