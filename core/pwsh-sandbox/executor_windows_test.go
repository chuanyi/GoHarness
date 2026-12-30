//go:build windows

package pwsandbox_test

import (
	"context"
	"io"
	"log/slog"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	pwsandbox "go-harness/core/pwsh-sandbox"
	"go-harness/core/sandbox"
	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	shellruntime "go-harness/core/shell"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

// newPwshHarness wires shell (forced to ShellPwsh) + sandboxPolicy +
// tools + pwsh-sandbox into a fresh ctx.
func newPwshHarness(t *testing.T, policy *sandboxpolicy.Policy) (*cordis.Context, *tools.ToolRuntime) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Provide("tools", rt, nil); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	localRT := shellruntime.NewLocalRuntime(t.TempDir(), logger)
	se := shellruntime.ShellExec{
		Runtime: localRT,
		Shell:   shellruntime.ShellSpec{Kind: shellruntime.ShellPwsh, Name: "pwsh", Arg: "-NoProfile", Extras: []string{"-NonInteractive", "-Command"}},
		Cwd:     localRT.Cwd,
	}
	localRT.DefaultTimeout = 10 * time.Second
	if _, err := ctx.Provide("shell", &se, nil); err != nil {
		t.Fatal(err)
	}
	if policy != nil {
		if _, err := ctx.Provide("sandboxPolicy", policy, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := pwsandbox.RegisterPwshTool(ctx, se, se.Runtime.(*shellruntime.LocalRuntime).DefaultTimeout, policy, logger); err != nil {
		t.Fatal(err)
	}
	return ctx, rt
}

func newPolicy(t *testing.T) *sandboxpolicy.Policy {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	store.Prepare("agent_1", session.PrepareOptions{})
	return sandboxpolicy.NewPolicy(ctx, store)
}

func execPwsh(t *testing.T, rt *tools.ToolRuntime, command string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      "pwsh",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"command":"` + command + `"}`)),
		AgentID:   "agent_1",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestPwshEncodingPrefixShape: contract check on the UTF-8 prefix the
// pwsh tool prepends to user commands. PowerShell 5.x compatibility
// requires the try/catch around [Console]::OutputEncoding; pipe stdout
// uses $OutputEncoding.
func TestPwshEncodingPrefixShape(t *testing.T) {
	// The prefix now lives in core/shell as the exported
	// PwshEncodingPrefix() (shared with ShellEncodingPrefix router);
	// we exercise both the function's shape and the pwsh tool's
	// description which advertises UTF-8 forcing.
	prefix := shellruntime.PwshEncodingPrefix()
	if !strings.Contains(prefix, "[Console]::OutputEncoding") {
		t.Fatalf("prefix should set [Console]::OutputEncoding: %q", prefix)
	}
	if !strings.Contains(prefix, "$OutputEncoding") {
		t.Fatalf("prefix should set $OutputEncoding (pipe path): %q", prefix)
	}
	if !strings.Contains(prefix, "try") || !strings.Contains(prefix, "catch") {
		t.Fatalf("prefix should wrap [Console]::OutputEncoding in try/catch for PowerShell 5.x nul-handle case: %q", prefix)
	}

	_, rt := newPwshHarness(t, nil)
	def, ok := rt.Get("pwsh")
	if !ok {
		t.Fatal("pwsh tool not registered")
	}
	if !strings.Contains(def.Description, "forced to UTF-8") {
		t.Fatalf("description should advertise UTF-8 forcing: %q", def.Description)
	}
}

// TestPwshTool_RejectsUnderReadOnly: read-only mode denies pwsh tool
// with the dsh verbatim error before reaching RunShellTool.
func TestPwshTool_RejectsUnderReadOnly(t *testing.T) {
	pol := newPolicy(t)
	if err := pol.SetMode("agent_1", sandboxpolicy.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	_, rt := newPwshHarness(t, pol)
	res := execPwsh(t, rt, "Write-Output should-not-run")
	if !res.IsError {
		t.Fatalf("expected rejection; got %+v", res)
	}
	if !strings.Contains(res.Error, "[sandbox: file access denied under read-only mode]\n[sandbox: escalation available — retry this exact command") {
		t.Fatalf("error should match dsh verbatim; got %q", res.Error)
	}
}

// fakeAsker answers sandbox escalations for the escalation tests.
type fakeAsker struct {
	answer string
	asks   []sandbox.ApprovalAsk
}

func (f *fakeAsker) AskEscalation(a sandbox.ApprovalAsk) string {
	f.asks = append(f.asks, a)
	return f.answer
}

func execPwshArgs(t *testing.T, rt *tools.ToolRuntime, args string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID: "c1", Name: "pwsh", Arguments: losslessjson.MustUnmarshal([]byte(args)),
		AgentID: "agent_1", Signal: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestPwshEscalationRunsOnceAfterApproval pins the dsh escalation
// sequence on the shell tool: the fields are advertised under a policy,
// a strictly wider request asks with the dsh reason and runs this one
// call under the granted mode, a rejection keeps it denied.
func TestPwshEscalationRunsOnceAfterApproval(t *testing.T) {
	pol := newPolicy(t)
	if err := pol.SetMode("agent_1", sandboxpolicy.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	ctx, rt := newPwshHarness(t, pol)
	asker := &fakeAsker{answer: sandbox.OutcomeAllowedOnce}
	if _, err := ctx.Provide("approval", asker, nil); err != nil {
		t.Fatal(err)
	}
	def, _ := rt.Get("pwsh")
	props := def.Parameters.(map[string]any)["properties"].(map[string]any)
	if props["sandbox_permissions"] == nil || props["justification"] == nil {
		t.Fatal("escalation fields not advertised under a sandbox policy")
	}
	res := execPwshArgs(t, rt, `{"command":"Write-Output escalated-ok","sandbox_permissions":"danger-full-access","justification":"print a marker"}`)
	if _, err := osexec.LookPath("pwsh"); err != nil {
		// No pwsh on this host: the call must still have passed the
		// sandbox and reached the spawn.
		if !res.IsError || strings.Contains(res.Error, "[sandbox:") || !strings.Contains(res.Error, "start") {
			t.Fatalf("escalated call did not reach the spawn: %+v", res)
		}
	} else if res.IsError || !strings.Contains(res.Content[0].Text, "escalated-ok") {
		t.Fatalf("escalated run: %+v", res)
	}
	if len(asker.asks) != 1 || asker.asks[0].Reason != "escalate sandbox to danger-full-access: print a marker" || asker.asks[0].CallID != "c1" {
		t.Fatalf("asks = %+v", asker.asks)
	}
	// The grant was one-shot: the standing mode still refuses.
	if res := execPwsh(t, rt, "Write-Output again"); !res.IsError {
		t.Fatalf("grant leaked into the next call: %+v", res)
	}
	asker.answer = sandbox.OutcomeRejected
	res = execPwshArgs(t, rt, `{"command":"Write-Output nope","sandbox_permissions":"workspace-write","justification":"why"}`)
	if !res.IsError || !strings.Contains(res.Error, `the user rejected escalating this command to "workspace-write"`) {
		t.Fatalf("rejected escalation: %+v", res)
	}
}
