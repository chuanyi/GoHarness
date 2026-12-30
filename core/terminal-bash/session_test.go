package terminalbash

import (
	"strings"
	"testing"
	"time"

	"go-harness/core/terminal"
)

// recordingHandle wraps aliveHandle to capture every Write() call, so
// tests can assert the exact bytes sent to the PTY.
type recordingHandle struct {
	*aliveHandle
	writes []string
}

func newRecordingHandle() *recordingHandle {
	return &recordingHandle{aliveHandle: newAliveHandle()}
}

func (h *recordingHandle) Write(data string) error {
	h.writes = append(h.writes, data)
	return h.aliveHandle.Write(data)
}

// TestStartSendSubmitsWithCarriageReturn pins the 2026-09-25 fix: a
// submitted send must write text+"\r", matching dsh (session.ts:391 —
// request.submit ? CR : empty string) and how a real
// Enter key actually behaves. The Go port previously appended "\n"
// instead: PSReadLine (pwsh) treats an unsubmitted '\n' as an
// embedded newline inside the current multi-line edit buffer rather
// than Enter, so the line is never executed — every terminal_send
// just appended more text to one never-submitted buffer, visible as
// an ever-growing "continuation prompt" (">> ") in real sessions.
func TestStartSendSubmitsWithCarriageReturn(t *testing.T) {
	h := newRecordingHandle()
	sess := NewLocalPtySession(ResolveConfig(Config{ShellDialect: "bash"}), h)

	op := sess.StartSend(terminal.TerminalSendRequest{Text: "ls", Submit: true})
	op.Cancel() // fast-settle via run()'s cancel branch
	<-op.Done()

	if len(h.writes) != 1 || h.writes[0] != "ls\r" {
		t.Fatalf("writes = %v, want exactly [%q]", h.writes, "ls\r")
	}
}

// TestStartSendNoSubmitWritesTextOnly ensures Submit:false (used by
// the startup probe and explicit non-submitting sends) never appends
// a carriage return.
func TestStartSendNoSubmitWritesTextOnly(t *testing.T) {
	h := newRecordingHandle()
	sess := NewLocalPtySession(ResolveConfig(Config{ShellDialect: "bash"}), h)

	op := sess.StartSend(terminal.TerminalSendRequest{Text: "partial", Submit: false})
	op.Cancel()
	<-op.Done()

	if len(h.writes) != 1 || strings.HasSuffix(h.writes[0], "\r") || strings.HasSuffix(h.writes[0], "\n") {
		t.Fatalf("writes = %v, want %q with no trailing CR/LF", h.writes, "partial")
	}
}

// TestSendOperationSettleCapturesViewport pins the 2026-09-25 fix:
// settle() previously reset the output buffer before ever reading it
// into the result — o.output.Reset() ran first, and no code path
// assigned the "viewport" variable from o.output at all — so Viewport
// was always "" regardless of what the shell had actually printed.
// terminal_send always rendered "(no new output)".
func TestSendOperationSettleCapturesViewport(t *testing.T) {
	op := newLocalSendOp(nil, terminal.TerminalSendRequest{})
	op.append("hello from the shell\n", false)
	op.settle(terminal.WaitReasonInferredIdle, terminal.RunningStatus(), false)

	select {
	case res := <-op.Done():
		if res.Viewport != "hello from the shell\n" {
			t.Fatalf("Viewport = %q, want the appended output", res.Viewport)
		}
		if res.SessionStatus.Kind != "running" {
			t.Fatalf("SessionStatus.Kind = %q, want running", res.SessionStatus.Kind)
		}
	default:
		t.Fatal("settle did not publish a result")
	}
}

// TestSendOperationSettleIsIdempotent ensures a second settle call
// (e.g. session_exit racing a natural completion) doesn't panic or
// overwrite the first published result.
func TestSendOperationSettleIsIdempotent(t *testing.T) {
	op := newLocalSendOp(nil, terminal.TerminalSendRequest{})
	op.append("first\n", false)
	op.settle(terminal.WaitReasonInferredIdle, terminal.RunningStatus(), false)
	op.settle(terminal.WaitReasonSessionExit, terminal.ExitedStatus(nil, ""), true)

	res := <-op.Done()
	if res.WaitReason != terminal.WaitReasonInferredIdle {
		t.Fatalf("second settle overwrote the first: WaitReason = %q", res.WaitReason)
	}
}

// TestStartSendClearsActiveAfterSettle pins the 2026-09-25 fix: before
// it, s.active was set on the first StartSend and never reset, so
// EVERY subsequent terminal_send on the same session refused forever
// with SEND_ACTIVE — silently, since the tool layer never checked
// StartSend's returned operation for Err() (see the paired fix in
// core/tool-terminal/plugin.go), rendering as a confusing
// "(no new output)" + "exited code=null signal=null" instead of the
// real reason. A real session transcript showed exactly this: the
// first terminal_send on a freshly-opened terminal succeeded, and
// every one after it on that same session failed the same way.
func TestStartSendClearsActiveAfterSettle(t *testing.T) {
	h := newAliveHandle()
	sess := NewLocalPtySession(ResolveConfig(Config{ShellDialect: "bash"}), h)

	op1 := sess.StartSend(terminal.TerminalSendRequest{Text: "first", Submit: true})
	if fs, ok := op1.(*failedSendOp); ok {
		t.Fatalf("first StartSend unexpectedly failed: %v", fs.Err())
	}

	// A second send while op1 is still active must be refused —
	// SEND_ACTIVE fencing itself is correct and must not regress.
	op2 := sess.StartSend(terminal.TerminalSendRequest{Text: "second", Submit: true})
	fs2, ok := op2.(*failedSendOp)
	if !ok || fs2.Err() == nil {
		t.Fatal("second concurrent StartSend should have failed with SEND_ACTIVE")
	}

	// Settle op1 (Cancel drives run()'s cancel branch into settle()).
	op1.Cancel()
	select {
	case <-op1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("op1 never settled")
	}

	// The regression: a third StartSend, issued only after op1 has
	// genuinely settled, must succeed — s.active must have been
	// cleared by settle(), not left dangling forever.
	op3 := sess.StartSend(terminal.TerminalSendRequest{Text: "third", Submit: true})
	if fs, ok := op3.(*failedSendOp); ok {
		t.Fatalf("third StartSend was refused after op1 settled: %v (s.active was not cleared)", fs.Err())
	}
}
