// Package bashsandbox — bash tool registration. Mirrors the dsh
// bash-sandbox + tool-bash shape: each invocation consults
// sandboxPolicy.ModeFor, checks AllowedCommand, and routes
// non-danger-full-access calls through the confinement seam. The tool
// body is the shared shell.RegisterShellTool (job-backed foreground,
// run_in_background, timeout promotion — dsh 0.1.7 tool-bash).

package bashsandbox

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gocordis/cordis"

	"go-harness/core/sandbox-policy"
	shellruntime "go-harness/core/shell"
	shellenv "go-harness/core/shell-env"
	"go-harness/core/tools"
)

// RegisterBashTool wires the model-facing `bash` tool onto the tools
// runtime, scoped to the plugin fiber's lifetime. The timeout argument
// is kept for callers; the effective default and cap come from the
// executor's live settings.
func RegisterBashTool(ctx *cordis.Context, se shellruntime.ShellExec, _ time.Duration,
	policy *sandboxpolicy.Policy, _ *slog.Logger) error {
	prefix := shellruntime.ShellEncodingPrefix(se.Shell)
	encoding := ""
	if prefix != "" {
		encoding = "stdout/stderr are forced to UTF-8. "
	}
	description := fmt.Sprintf(
		"Execute a shell command (`%s %s`) and return its stdout/stderr. "+
			"Each call runs in a fresh shell; pass `workdir` instead of using `cd`. "+
			"Managed `$DSH_*` variables expose current harness environment facts. %s"+
			"Long output is truncated to its tail; the full output is saved to a file whose path is reported when available.",
		se.Shell.Name, strings.Join(append(append([]string{}, se.Shell.Extras...), se.Shell.Arg), " "), encoding,
	)
	return shellruntime.RegisterShellTool(ctx, shellruntime.ToolSpec{
		Name:                  "bash",
		Description:           description,
		Exec:                  se,
		Policy:                policy,
		CommandPrefix:         prefix,
		DshEnv:                DshEnvCollector(ctx),
		EnableRunInBackground: true,
		PromoteOnTimeout:      true,
		SectionName:           "tool:bash",
		SectionText:           "Check the [exit code: N] marker on every bash result; investigate failures before moving on.",
	})
}

// DshEnvCollector returns the per-call trusted DSH_* overlay (dsh
// ctx.shellEnv.collect), resolved at call time so a later-mounted
// shell-env registry is picked up.
func DshEnvCollector(ctx *cordis.Context) func(tools.RunContext) map[string]string {
	return func(rc tools.RunContext) map[string]string {
		reg, ok := cordis.GetAs[*shellenv.Registry](ctx, shellenv.ServiceName)
		if !ok {
			return nil
		}
		return reg.Collect(shellenv.Execution{SessionID: rc.AgentID})
	}
}
