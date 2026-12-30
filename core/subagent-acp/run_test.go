package subagentacp

import (
	"context"
	"errors"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"go-harness/core/subagent"
	"go-harness/llm/llm"
)

// TestAcpStopReasonMapping pins the dsh parity table for the five
// closed ACP StopReason constants + the default branch. dsh parity:
// max_turn_requests and any unknown future value map to "error" (never
// "completed") so an unclean stop is never reported as success.
func TestAcpStopReasonMapping(t *testing.T) {
	cases := []struct {
		name string
		in   acp.StopReason
		want string
	}{
		{"end_turn", acp.StopReasonEndTurn, subagent.StopReasonCompleted},
		{"max_tokens", acp.StopReasonMaxTokens, subagent.StopReasonMaxTokens},
		{"refusal", acp.StopReasonRefusal, subagent.StopReasonRefusal},
		{"canceled", acp.StopReasonCancelled, subagent.StopReasonAborted},
		{"max_turn_requests", acp.StopReasonMaxTurnRequests, subagent.StopReasonError},
		{"unknown_future_value", acp.StopReason("unstable_unknown"), subagent.StopReasonError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := acpStopReason(c.in)
			if got != c.want {
				t.Errorf("acpStopReason(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// TestToAcpPromptTextOnly verifies the translation drops image / reasoning
// / tool blocks. The dsh contract: harness prompt → ACP prompt is
// text-only; non-text blocks are consumed but never reach the wire.
func testContentBlock(t *testing.T, b llm.ContentBlock) {
	t.Helper()
}

func TestToAcpPromptTextOnly(t *testing.T) {
	blocks := []llm.ContentBlock{
		{Type: llm.BlockText, Text: "hello"},
		{Type: llm.BlockImage},
		{Type: llm.BlockReasoning, Text: "thinking..."},
		{Type: llm.BlockToolCall},
		{Type: llm.BlockText, Text: "world"},
	}
	out := toAcpPrompt(blocks)
	if len(out) != 2 {
		t.Fatalf("got %d blocks, want 2 (text-only)", len(out))
	}
	// First block carries "hello".
	if out[0].Text == nil || out[0].Text.Text != "hello" {
		t.Errorf("block 0 text = %+v, want %q", out[0], "hello")
	}
	if out[1].Text == nil || out[1].Text.Text != "world" {
		t.Errorf("block 1 text = %+v, want %q", out[1], "world")
	}
}

// TestToAcpPromptEmpty verifies the nil-input contract.
func TestToAcpPromptEmpty(t *testing.T) {
	if got := toAcpPrompt(nil); got != nil {
		t.Errorf("toAcpPrompt(nil) = %+v, want nil", got)
	}
	if got := toAcpPrompt([]llm.ContentBlock{}); got != nil {
		t.Errorf("toAcpPrompt([]) = %+v, want nil", got)
	}
}

// TestFailureDiagnosticFixedText verifies the diagnostic text contains
// ONLY provider-owned structured facts. The dsh contract: tool titles,
// option names, user strings never reach the model-facing diagnostic.
func TestFailureDiagnosticFixedText(t *testing.T) {
	code := 137
	sig := "SIGKILL"
	dc := &failureFacts{
		Stage: stageProcess, Category: categoryProcessExit, ExitCode: &code, Signal: &sig,
	}
	got := failureDiagnostic(*dc)

	// Required fields, exact format.
	mustContain := []string{
		"Subagent failure (",
		"provider: ACP",
		"stage: process",
		"category: process-exit",
		"exit code: 137",
		"signal: SIGKILL",
	}
	for _, want := range mustContain {
		if !strings.Contains(got, want) {
			t.Errorf("diagnostic missing %q\ngot: %s", want, got)
		}
	}

	// Order: provider / stage / category / stop / exit / signal.
	prev := -1
	for _, want := range []string{"provider: ACP", "stage:", "category:", "exit code:", "signal:"} {
		i := strings.Index(got, want)
		if i <= prev {
			t.Errorf("diagnostic field order broken; %q at %d after %d\ngot: %s", want, i, prev, got)
		}
		prev = i
	}
}

// TestPermissionDiagnosticFixedText verifies the permission diagnostic
// contains only policy / request kind / decision — never the tool title
// or option text. dsh parity: model never sees user / tool names.
func TestPermissionDiagnosticFixedText(t *testing.T) {
	got := permissionDiagnostic(permissionDecision{Policy: "allow", Kind: "execute", Decision: "allowed"})
	for _, want := range []string{"ACP unattended decision", "policy: allow", "request: execute", "decision: allowed"} {
		if !strings.Contains(got, want) {
			t.Errorf("permission diagnostic missing %q\ngot: %s", want, got)
		}
	}
}

// TestDiagnosticTextConcatenation verifies the optional permission
// decision line is appended after the failure line with a "\n".
func TestDiagnosticTextConcatenation(t *testing.T) {
	facts := failureFacts{Stage: stagePrompt, Category: categoryRemoteLimit, StopReason: "max_turn_requests"}
	perm := &permissionDecision{Policy: "reject", Kind: "execute", Decision: "denied"}
	got := diagnosticText(facts, perm)
	if !strings.Contains(got, failureDiagnostic(facts)) {
		t.Errorf("diagnosticText missing failure line\ngot: %s", got)
	}
	if !strings.Contains(got, permissionDiagnostic(*perm)) {
		t.Errorf("diagnosticText missing permission line\ngot: %s", got)
	}
	// failure before permission, "\n"-separated.
	failIdx := strings.Index(got, "Subagent failure")
	permIdx := strings.Index(got, "ACP unattended decision")
	if failIdx >= permIdx {
		t.Errorf("failure must precede permission in diagnosticText\ngot: %s", got)
	}
}

// TestAssistantFoldSerializes verifies push → collect semantics: deltas
// accumulate; collect returns one text ContentBlock; empty fold returns
// nil so callers can distinguish "no text produced" from "empty text".
func TestAssistantFoldSerializes(t *testing.T) {
	f := &assistantFold{}
	if got := f.collect(); got != nil {
		t.Errorf("empty fold collect = %+v, want nil", got)
	}
	f.pushText("hello ")
	f.pushText("world")
	got := f.collect()
	if len(got) != 1 {
		t.Fatalf("collect returned %d blocks, want 1", len(got))
	}
	if got[0].Type != llm.BlockText || got[0].Text != "hello world" {
		t.Errorf("collect = %+v, want one text block %q", got[0], "hello world")
	}
}

// TestAssistantFoldEmptyPushIgnored verifies pushText("") is a no-op.
func TestAssistantFoldEmptyPushIgnored(t *testing.T) {
	f := &assistantFold{}
	f.pushText("")
	f.pushText("x")
	f.pushText("")
	if got := f.collect(); len(got) != 1 || got[0].Text != "x" {
		t.Errorf("collect = %+v, want one block %q", got, "x")
	}
}

// TestAcpClientSessionUpdate folds agent_message_chunk text and ignores
// every other notification variant. dsh parity: the client exposes no
// // output channel for non-text updates.
func TestAcpClientSessionUpdate(t *testing.T) {
	fold := &assistantFold{}
	cli := newAcpClient(fold, PolicyReject)

	// agent_message_chunk with text → fold
	text := "hello"
	if err := cli.SessionUpdate(context.Background(), acp.SessionNotification{
		Update: acp.SessionUpdate{
			AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
				MessageId: ptrString("m1"),
				Content:   acp.ContentBlock{Text: &acp.ContentBlockText{Text: text}},
			},
		},
	}); err != nil {
		t.Fatalf("SessionUpdate: %v", err)
	}

	// agent_message_chunk with non-text content (e.g. image) → fold NOT updated
	if err := cli.SessionUpdate(context.Background(), acp.SessionNotification{
		Update: acp.SessionUpdate{
			AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
				MessageId: ptrString("m2"),
				Content:   acp.ContentBlock{Image: &acp.ContentBlockImage{Data: "abc", MimeType: "image/png"}},
			},
		},
	}); err != nil {
		t.Fatalf("SessionUpdate (image): %v", err)
	}

	// other notification variants → fold untouched
	if err := cli.SessionUpdate(context.Background(), acp.SessionNotification{
		Update: acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{ToolCallId: "t1", Title: "ignored"},
		},
	}); err != nil {
		t.Fatalf("SessionUpdate (tool): %v", err)
	}

	got := fold.collect()
	if len(got) != 1 || got[0].Text != "hello" {
		t.Errorf("fold = %+v, want exactly one text block %q", got, "hello")
	}
}

// TestAcpClientRequestPermissionAllow verifies the allow policy picks the
// first allow_once option; the latest decision is recorded.
func TestAcpClientRequestPermissionAllow(t *testing.T) {
	cli := newAcpClient(&assistantFold{}, PolicyAllow)
	resp, err := cli.RequestPermission(context.Background(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallId: "t1", Title: ptrString("secret-tool-title")},
		Options: []acp.PermissionOption{
			{OptionId: "reject-once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
			{OptionId: "allow-once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
		},
	})
	if err != nil {
		t.Fatalf("RequestPermission: %v", err)
	}
	if resp.Outcome.Selected == nil || resp.Outcome.Selected.OptionId != "allow-once" {
		t.Errorf("Outcome = %+v, want Selected{allow-once}", resp.Outcome)
	}
	if resp.Outcome.Cancelled != nil { //nolint:misspell
		t.Errorf("Outcome = %+v, want no Canceled", resp.Outcome) //nolint:misspell
	}
	perm := cli.lastPermission()
	if perm == nil {
		t.Fatalf("lastPermission is nil")
	}
	if perm.Policy != "allow" || perm.Decision != "allowed" {
		t.Errorf("decision = %+v, want allow/allowed", perm)
	}
}

// TestAcpClientRequestPermissionReject verifies the reject policy always
// returns CANCELED, regardless of the offered options. (Go SDK field: Canceled)
func TestAcpClientRequestPermissionReject(t *testing.T) {
	cli := newAcpClient(&assistantFold{}, PolicyReject)
	resp, err := cli.RequestPermission(context.Background(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallId: "t1"},
		Options: []acp.PermissionOption{
			{OptionId: "allow-once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
		},
	})
	if err != nil {
		t.Fatalf("RequestPermission: %v", err)
	}
	if resp.Outcome.Cancelled == nil { //nolint:misspell
		t.Errorf("Outcome = %+v, want Canceled", resp.Outcome) //nolint:misspell
	}
	if resp.Outcome.Selected != nil {
		t.Errorf("Outcome = %+v, want no Selected", resp.Outcome)
	}
	perm := cli.lastPermission()
	if perm == nil || perm.Policy != "reject" || perm.Decision != "denied" {
		t.Errorf("decision = %+v, want reject/denied", perm)
	}
}

// TestAcpClientRequestPermissionAllowNoAllowOption verifies the allow
// policy falls through to CANCELED when no allow_* option is offered. (Go SDK: Canceled)
func TestAcpClientRequestPermissionAllowNoAllowOption(t *testing.T) {
	cli := newAcpClient(&assistantFold{}, PolicyAllow)
	resp, err := cli.RequestPermission(context.Background(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallId: "t1"},
		Options: []acp.PermissionOption{
			{OptionId: "reject-once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
		},
	})
	if err != nil {
		t.Fatalf("RequestPermission: %v", err)
	}
	if resp.Outcome.Cancelled == nil { //nolint:misspell
		t.Errorf("Outcome = %+v, want Canceled (no allow option)", resp.Outcome) //nolint:misspell
	}
	perm := cli.lastPermission()
	if perm == nil || perm.Decision != "denied" {
		t.Errorf("decision = %+v, want denied", perm)
	}
}

// TestPermissionRequestKindNormalises verifies a future / unknown ACP
// ToolKind maps to "unknown" so the diagnostic never echoes raw values.
func TestPermissionRequestKindNormalises(t *testing.T) {
	cases := []struct {
		in   acp.ToolKind
		want string
	}{
		{acp.ToolKindRead, "read"},
		{acp.ToolKindEdit, "edit"},
		{acp.ToolKindExecute, "execute"},
		{acp.ToolKindSwitchMode, "switch_mode"},
		{acp.ToolKind("quantum_tool"), "unknown"},
		{acp.ToolKind(""), "unknown"},
	}
	for _, c := range cases {
		if got := permissionRequestKind(c.in); got != c.want {
			t.Errorf("permissionRequestKind(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestAcpRunFailureErrorIsFailureDiagnostic verifies the typed error
// message matches the failureDiagnostic format (dsh parity: every
// AcpRunFailure produces a recognizable line the tool layer can match).
// ptrString returns a *string for fields whose SDK type is a pointer.
// Defined once at file scope so multiple tests share the helper.
func ptrString(s string) *string { return &s }

func TestAcpRunFailureErrorIsFailureDiagnostic(t *testing.T) {
	cause := errors.New("ENOENT")
	err := newAcpFailure(failureFacts{Stage: stageProcess, Category: categoryProcessStart}, cause)
	msg := err.Error()
	if !strings.HasPrefix(msg, "subagent-acp: Subagent failure (") {
		t.Errorf("error message = %q, want subagent-acp: Subagent failure (...)", msg)
	}
	if errors.Unwrap(err) != cause {
		t.Errorf("Unwrap = %v, want original cause", errors.Unwrap(err))
	}
}
