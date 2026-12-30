// bash-sandbox: bash tool registration tests. The four "shape" tests
// here were previously in core/shell/shell_test.go; Phase 12c moved
// them here alongside the tool registration code. The two
// policy-aware tests cover the read-only / workspace-write gates.
package bashsandbox_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	bashsandbox "go-harness/core/bash-sandbox"
	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	shellruntime "go-harness/core/shell"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// gitBashCandidatePaths lists well-known install locations for Git
// for Windows. Order matters — first match wins. Git Bash is the only
// bash we trust in tests because:
//   - The Windows Store Ubuntu launcher (`bash.exe` under
//     `WindowsApps`) requires WSL which is unreliable in CI/sandboxed
//     environments (its /etc/fstab mount failures emit WSL noise to
//     stderr even when bash exits 0).
//   - `C:\Windows\System32\bash.exe` is the WSL relauncher — same
//     problem (and slower: it spawns wsl.exe).
//
// We must pin the test's bash to one of these paths because
// `exec.LookPath("bash")` resolves to whichever `bash.exe` appears
// first in PATH, and PATH ordering is host-dependent (claude-code's
// PowerShell tool, this bash sandbox's git-bash env, WSL, etc. all
// disagree). Letting PATH decide caused TestBashToolRendersOutput to
// flake with WSL "Failed to translate" stderr noise on some hosts.
var gitBashCandidatePaths = []string{
	`C:\Program Files\Git\usr\bin\bash.exe`,
	`C:\Program Files (x86)\Git\usr\bin\bash.exe`,
}

// findGitBash returns the absolute path to a usable Git Bash binary,
// or "" if none of the candidate paths exist. Callers should
// `t.Skip(...)` on empty so missing Git Bash is a clean skip, not a
// flaky failure.
func findGitBash() string {
	for _, p := range gitBashCandidatePaths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// newShellExec builds a minimal ShellExec bound to a tempdir and
// pinned to Git Bash (skips when Git Bash isn't installed).
func newShellExec(t *testing.T) shellruntime.ShellExec {
	t.Helper()
	bashPath := findGitBash()
	if bashPath == "" {
		t.Skip("Git Bash not found at any candidate path; install Git for Windows or set GITHACK_BASH env to override")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt := shellruntime.NewLocalRuntime(t.TempDir(), logger)
	return shellruntime.ShellExec{
		Runtime: rt,
		Shell:   shellruntime.ShellSpec{Kind: shellruntime.ShellBash, Name: bashPath, Arg: "-c"},
		Cwd:     rt.Cwd,
	}
}

// newBashHarness wires shell + sandboxPolicy + tools + bash-sandbox
// into a fresh ctx. Returns ctx, the tools runtime, and the ShellExec.
func newBashHarness(t *testing.T, policy *sandboxpolicy.Policy) (*cordis.Context, *tools.ToolRuntime, shellruntime.ShellExec) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Provide("tools", rt, nil); err != nil {
		t.Fatal(err)
	}
	se := newShellExec(t)
	se.Runtime.(*shellruntime.LocalRuntime).DefaultTimeout = 10 * time.Second
	if _, err := ctx.Provide("shell", &se, nil); err != nil {
		t.Fatal(err)
	}
	if policy != nil {
		if _, err := ctx.Provide("sandboxPolicy", policy, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := bashsandbox.RegisterBashTool(ctx, se, se.Runtime.(*shellruntime.LocalRuntime).DefaultTimeout, policy, ctx.Logger()); err != nil {
		t.Fatal(err)
	}
	return ctx, rt, se
}

func newPolicy(t *testing.T) (*cordis.Context, *sandboxpolicy.Policy) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	// Prepare a session for "agent_1" so SetMode can append the
	// sandbox/mode event to its log.
	store.Prepare("agent_1", session.PrepareOptions{})
	pol := sandboxpolicy.NewPolicy(ctx, store)
	return ctx, pol
}

func execBash(t *testing.T, rt *tools.ToolRuntime, command string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      "bash",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"command":"` + escapeJSON(command) + `"}`)),
		AgentID:   "agent_1",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func escapeJSON(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestBashToolRendersOutput(t *testing.T) {
	_, rt, _ := newBashHarness(t, nil)
	res := execBash(t, rt, "echo tool-ok")
	if res.IsError {
		t.Fatalf("bash tool: %+v", res)
	}
	// dsh renderResult: a clean exit carries no marker.
	if !strings.Contains(res.Content[0].Text, "tool-ok") ||
		strings.Contains(res.Content[0].Text, "[exit code:") {
		t.Fatalf("render: %q", res.Content[0].Text)
	}
	if val, _ := res.Value.(map[string]any); val["kind"] != "foreground" {
		t.Fatalf("value kind = %v", val["kind"])
	}
	failed := execBash(t, rt, "exit 3")
	if !strings.HasSuffix(failed.Content[0].Text, "[exit code: 3]") {
		t.Fatalf("nonzero exit render: %q", failed.Content[0].Text)
	}
}

func TestBashToolRequiresApproval(t *testing.T) {
	_, rt, _ := newBashHarness(t, nil)
	rt.SetApprovalHook(func(input tools.ExecutionInput, def *tools.ToolDefinition) (bool, string, error) {
		return false, "denied", nil
	})
	res := execBash(t, rt, "echo should-not-run")
	if !res.IsError || !strings.Contains(res.Error, "denied") {
		t.Fatalf("bash must be gated: %+v", res)
	}
}

func TestBashToolSessionCwd(t *testing.T) {
	_, rt, se := newBashHarness(t, nil)
	ws := t.TempDir()
	sess := session.FromLog(session.Header{Version: 0, ID: "s1", CreatedAt: 1, Cwd: ws}, nil)
	cmd := printCwdCmd(se.Shell)
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      "bash",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"command":"` + escapeJSON(cmd) + `"}`)),
		AgentID:   "agent_1",
		Session:   sess,
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("bash with session: %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, filepath.Base(ws)) {
		t.Fatalf("bash workdir not session cwd (leaf %q): %q", filepath.Base(ws), res.Content[0].Text)
	}
}

func printCwdCmd(s shellruntime.ShellSpec) string {
	switch s.Kind {
	case shellruntime.ShellPwsh:
		return "(Get-Location).Path"
	case shellruntime.ShellCmd:
		return "cd"
	default:
		return "pwd"
	}
}

func TestBashToolEmptyCommand(t *testing.T) {
	_, rt, _ := newBashHarness(t, nil)
	res := execBash(t, rt, "   ")
	if !res.IsError || !strings.Contains(res.Error, "命令为空") {
		t.Fatalf("empty command: %+v", res)
	}
}

// TestBashTool_FailsClosedUnderWorkspaceWrite: workspace-write with no
// usable ConfineBackend on this host refuses to run unconfined; the
// infrastructure failure is a tool error (dsh tool-bash throws).
func TestBashTool_FailsClosedUnderWorkspaceWrite(t *testing.T) {
	_, pol := newPolicy(t)
	if err := pol.SetMode("agent_1", sandboxpolicy.ModeWorkspaceWrite); err != nil {
		t.Fatal(err)
	}
	_, rt, _ := newBashHarness(t, pol)
	res := execBash(t, rt, "echo workspace-write-ok")
	if !res.IsError || !strings.Contains(res.Error, "no sandbox backend is usable") {
		t.Fatalf("expected UnavailableError tool error; got %+v", res)
	}
}

// TestBashTool_RejectsUnderReadOnly: bash tool rejects read-only mode
// with the dsh verbatim error before reaching RunShellTool.
func TestBashTool_RejectsUnderReadOnly(t *testing.T) {
	_, pol := newPolicy(t)
	if err := pol.SetMode("agent_1", sandboxpolicy.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	_, rt, _ := newBashHarness(t, pol)
	res := execBash(t, rt, "echo should-not-run")
	if !res.IsError {
		t.Fatalf("expected rejection; got %+v", res)
	}
	if !strings.Contains(res.Error, "[sandbox: file access denied under read-only mode]\n[sandbox: escalation available — retry this exact command") {
		t.Fatalf("error should match dsh verbatim; got %q", res.Error)
	}
}
