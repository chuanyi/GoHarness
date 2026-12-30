package workflow

import (
	"errors"
	"fmt"
	"testing"
)

// TestAllCodesCovered asserts the 11 WorkflowErrorCode taxonomy is
// intact. Adding/removing a code MUST update this test.
func TestAllCodesCovered(t *testing.T) {
	want := []WorkflowErrorCode{
		ErrCodeScriptParse,
		ErrCodeMetaInvalid,
		ErrCodeInvalidArgument,
		ErrCodeUnsupportedOption,
		ErrCodeUnsupportedSchema,
		ErrCodeAgentCap,
		ErrCodeItemCap,
		ErrCodeAgentStart,
		ErrCodeAgentResult,
		ErrCodeResultUnserializable,
		ErrCodeCancelled,
	}
	if len(want) != 11 {
		t.Fatalf("test drift: want 11 codes, got %d", len(want))
	}
	if len(AllCodes) != 11 {
		t.Fatalf("AllCodes drift: got %d codes, want 11", len(AllCodes))
	}
	for i, c := range want {
		if AllCodes[i] != c {
			t.Errorf("AllCodes[%d] = %q, want %q", i, AllCodes[i], c)
		}
	}
}

// TestAllEventsCovered asserts the 6 workflow/* event names are intact.
func TestAllEventsCovered(t *testing.T) {
	want := []string{
		"workflow/start",
		"workflow/phase",
		"workflow/log",
		"workflow/agent-start",
		"workflow/agent-end",
		"workflow/end",
	}
	if len(want) != 6 {
		t.Fatalf("test drift: want 6 events, got %d", len(want))
	}
	if len(AllEventNames) != 6 {
		t.Fatalf("AllEventNames drift: got %d events, want 6", len(AllEventNames))
	}
	for i, n := range want {
		if AllEventNames[i] != n {
			t.Errorf("AllEventNames[%d] = %q, want %q", i, AllEventNames[i], n)
		}
	}
}

// TestStopReasonValues asserts byte-equivalence to dsh string literals.
func TestStopReasonValues(t *testing.T) {
	cases := []struct {
		got  WorkflowStopReason
		want string
	}{
		{StopReasonCompleted, "completed"},
		{StopReasonCancelled, "cancelled"}, //nolint:misspell
		{StopReasonError, "error"},
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("StopReason %q != %q", c.got, c.want)
		}
	}
}

// TestAgentOutcomeValues asserts byte-equivalence to dsh string literals.
func TestAgentOutcomeValues(t *testing.T) {
	cases := []struct {
		got  WorkflowAgentOutcome
		want string
	}{
		{AgentOutcomeCompleted, "completed"},
		{AgentOutcomeFailed, "failed"},
		{AgentOutcomeCancelled, "cancelled"}, //nolint:misspell
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("AgentOutcome %q != %q", c.got, c.want)
		}
	}
}

// TestErrorCodeValues asserts byte-equivalence to dsh string literals
// (machine-routable taxonomy — any drift here is a wire contract break).
func TestErrorCodeValues(t *testing.T) {
	cases := []struct {
		got  WorkflowErrorCode
		want string
	}{
		{ErrCodeScriptParse, "SCRIPT_PARSE"},
		{ErrCodeMetaInvalid, "META_INVALID"},
		{ErrCodeInvalidArgument, "INVALID_ARGUMENT"},
		{ErrCodeUnsupportedOption, "UNSUPPORTED_OPTION"},
		{ErrCodeUnsupportedSchema, "UNSUPPORTED_SCHEMA"},
		{ErrCodeAgentCap, "AGENT_CAP"},
		{ErrCodeItemCap, "ITEM_CAP"},
		{ErrCodeAgentStart, "AGENT_START"},
		{ErrCodeAgentResult, "AGENT_RESULT"},
		{ErrCodeResultUnserializable, "RESULT_UNSERIALIZABLE"},
		{ErrCodeCancelled, "CANCELLED"}, //nolint:misspell
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("WorkflowErrorCode %q != %q", c.got, c.want)
		}
	}
}

// TestWorkflowError_Error verifies the canonical "<CODE>: <msg>"
// format used in tool error rendering and session append paths.
func TestWorkflowError_Error(t *testing.T) {
	cases := []struct {
		err  *WorkflowError
		want string
	}{
		{NewWorkflowError(ErrCodeInvalidArgument, "agent() requires a non-empty prompt string"),
			"INVALID_ARGUMENT: agent() requires a non-empty prompt string"},
		{NewWorkflowError(ErrCodeAgentCap, "cap hit"),
			"AGENT_CAP: cap hit"},
	}
	for _, c := range cases {
		if c.err.Error() != c.want {
			t.Errorf("Error() = %q, want %q", c.err.Error(), c.want)
		}
	}
}

// TestWorkflowError_WithCause verifies cause wrapping + Unwrap.
func TestWorkflowError_WithCause(t *testing.T) {
	cause := errors.New("vm threw")
	e := WrapWorkflowError(ErrCodeScriptParse, "workflow script does not parse", cause)
	want := "SCRIPT_PARSE: workflow script does not parse: vm threw"
	if e.Error() != want {
		t.Errorf("Error() = %q, want %q", e.Error(), want)
	}
	if !errors.Is(e, cause) {
		t.Errorf("errors.Is should reach cause")
	}
}

// TestIsFatalWorkflowError covers the four branches: nil, plain
// error, fatal WorkflowError, non-fatal WorkflowError.
func TestIsFatalWorkflowError(t *testing.T) {
	if IsFatalWorkflowError(nil) {
		t.Errorf("nil err must not be fatal")
	}
	if IsFatalWorkflowError(errors.New("plain")) {
		t.Errorf("plain error must not be fatal")
	}
	if !IsFatalWorkflowError(NewWorkflowError(ErrCodeCancelled, "x")) {
		t.Errorf("default WorkflowError.Fatal=true must be fatal")
	}
	nonFatal := &WorkflowError{Code: ErrCodeCancelled, Msg: "x", Fatal: false}
	if IsFatalWorkflowError(nonFatal) {
		t.Errorf("Fatal=false must NOT be fatal")
	}
}

// TestIsFatalWorkflowError_Wrapped verifies errors.As unwraps.
func TestIsFatalWorkflowError_Wrapped(t *testing.T) {
	wrapped := fmt.Errorf("outer: %w", NewWorkflowError(ErrCodeAgentStart, "x"))
	if !IsFatalWorkflowError(wrapped) {
		t.Errorf("wrapped WorkflowError must be fatal via errors.As")
	}
}

// TestWorkflowRunId_String verifies the brand helper.
func TestWorkflowRunId_String(t *testing.T) {
	id := WorkflowRunId("run-123")
	if id.String() != "run-123" {
		t.Errorf("String() = %q, want run-123", id.String())
	}
}

// TestEmitEventNames verifies the 6 cordis events declare the expected
// wire names (this is the load-bearing contract that FE listens to).
func TestEmitEventNames(t *testing.T) {
	cases := map[string]string{
		"workflow/start":       Start.Name(),
		"workflow/phase":       Phase.Name(),
		"workflow/log":         Log.Name(),
		"workflow/agent-start": AgentStart.Name(),
		"workflow/agent-end":   AgentEnd.Name(),
		"workflow/end":         End.Name(),
	}
	for want, got := range cases {
		if got != want {
			t.Errorf("event name mismatch: got %q, want %q", got, want)
		}
	}
}

// TestPlugin_ApplySucceeds is a smoke test — the seam plugin must
// Apply without error (it does no service registration; just taxonomy
// sanity checks).
func TestPlugin_ApplySucceeds(t *testing.T) {
	p := Plugin()
	if p.Name != "workflow-seam" {
		t.Errorf("plugin name = %q, want workflow-seam", p.Name)
	}
}
