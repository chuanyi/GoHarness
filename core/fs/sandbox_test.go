package fs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/sandbox"
	"go-harness/core/tools"
)

// sandboxRuntime registers the dsh file tools over a confining sandbox
// whose standing mode and approval answer the test controls.
func sandboxRuntime(t *testing.T, root, mode, answer string, asks *[]sandbox.ApprovalAsk) *tools.ToolRuntime {
	t.Helper()
	rt := tools.NewRuntime(cordis.New())
	reg := func(def *tools.ToolDefinition) error { _, err := rt.Register(def); return err }
	sb := &fsSandbox{
		mode: func(string) string { return mode },
		approver: func() sandbox.Approver {
			return func(a sandbox.ApprovalAsk) string { *asks = append(*asks, a); return answer }
		},
	}
	noop := fileToolHooks{
		sb:              sb,
		emitObserved:    func(FsTarget, FsObservation, string) {},
		emitWriteIntent: func(FsTarget, string, int) *FsWriteIntent { return &FsWriteIntent{Kind: IntentCreateIfAbsent} },
		emitEditIntent:  func(FsTarget, string, int) (*FsVersion, error) { return nil, nil },
	}
	if err := registerDshFileTools(reg, NewLocal(root), noop); err != nil {
		t.Fatal(err)
	}
	return rt
}

func TestWriteReadOnlyDeniedWithEscalationHint(t *testing.T) {
	root := t.TempDir()
	var asks []sandbox.ApprovalAsk
	rt := sandboxRuntime(t, root, sandbox.ModeReadOnly, sandbox.OutcomeAllowedOnce, &asks)
	res := exec(t, rt, "write", `{"file_path":"a.txt","content":"x"}`)
	want := "[sandbox: file access denied under read-only mode]\n[sandbox: escalation available — retry this exact operation once"
	if !res.IsError || !strings.Contains(res.Error, want) || !strings.Contains(res.Error, CodeFsSandboxDenied) {
		t.Fatalf("read-only write: %+v", res)
	}
	// The sanctioned retry: one approved call under the wider mode.
	res = exec(t, rt, "write", `{"file_path":"a.txt","content":"x","sandbox_permissions":"workspace-write","justification":"save the report"}`)
	if res.IsError {
		t.Fatalf("escalated write: %+v", res)
	}
	if len(asks) != 1 || asks[0].Reason != "escalate sandbox to workspace-write: save the report" ||
		asks[0].DisplayReason["zh"] != "允许本次操作使用 workspace-write 权限：save the report" || asks[0].ToolName != "write" {
		t.Fatalf("asks = %+v", asks)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "x" {
		t.Fatalf("file = %q", b)
	}
}

func TestEscalationRefusalsAndPairing(t *testing.T) {
	root := t.TempDir()
	var asks []sandbox.ApprovalAsk
	rt := sandboxRuntime(t, root, sandbox.ModeWorkspaceWrite, sandbox.OutcomeRejected, &asks)
	cases := []struct{ args, want string }{
		{`{"file_path":"a","content":"x","sandbox_permissions":"danger-full-access"}`, "invalid escalation: sandbox_permissions requires a justification"},
		{`{"file_path":"a","content":"x","justification":"why"}`, "invalid escalation: justification is only valid together with sandbox_permissions"},
		{`{"file_path":"a","content":"x","sandbox_permissions":"danger-full-access","justification":"  "}`, "invalid justification: expected a non-empty sentence"},
		{`{"file_path":"a","content":"x","sandbox_permissions":"read-only","justification":"why"}`, `sandbox escalation to "read-only" is not strictly wider than this call's current "workspace-write" mode`},
		{`{"file_path":"a","content":"x","sandbox_permissions":"danger-full-access","justification":"why"}`, `the user rejected escalating this operation to "danger-full-access"; it stays denied, so stop and explain instead of working around it`},
	}
	for _, c := range cases {
		res := exec(t, rt, "write", c.args)
		if !res.IsError || !strings.Contains(res.Error, c.want) {
			t.Errorf("%s: %+v, want %q", c.args, res, c.want)
		}
	}
	if len(asks) != 1 {
		t.Fatalf("only the strictly wider, well-formed ask reaches approval; got %d", len(asks))
	}
	// Repeating the standing mode needs no approval.
	if res := exec(t, rt, "write", `{"file_path":"b","content":"x","sandbox_permissions":"workspace-write","justification":"why"}`); res.IsError || len(asks) != 1 {
		t.Fatalf("repeat standing mode: %+v asks=%d", res, len(asks))
	}
}

func TestOutsideWorkspaceFencedUnlessFullAccess(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "o.txt")
	args := `{"file_path":` + quote(target) + `,"content":"out"}`
	var asks []sandbox.ApprovalAsk
	rt := sandboxRuntime(t, root, sandbox.ModeWorkspaceWrite, sandbox.OutcomeAllowedOnce, &asks)
	res := exec(t, rt, "write", args)
	if !res.IsError || !strings.Contains(res.Error, "[sandbox: file access denied under workspace-write mode]") {
		t.Fatalf("outside write under workspace-write: %+v", res)
	}
	escalated := strings.TrimSuffix(args, "}") + `,"sandbox_permissions":"danger-full-access","justification":"write the shared config"}`
	if res := exec(t, rt, "write", escalated); res.IsError {
		t.Fatalf("escalated outside write: %+v", res)
	}
	if b, _ := os.ReadFile(target); string(b) != "out" {
		t.Fatalf("outside file = %q", b)
	}
	// Standing full access: unfenced without asking, and readable.
	full := sandboxRuntime(t, root, sandbox.ModeDangerFullAccess, sandbox.OutcomeRejected, &asks)
	if res := exec(t, full, "read", `{"file_path":`+quote(target)+`}`); res.IsError || !strings.Contains(res.Content[0].Text, "out") {
		t.Fatalf("full-access read outside: %+v", res)
	}
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}
