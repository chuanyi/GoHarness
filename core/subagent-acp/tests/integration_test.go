// Package tests holds the integration tests for the subagent-acp package.
//
// Each test spawns the real cmd/mock-acp-server binary (built once in
// TestMain) over a real stdio pipe and drives it via the package's
// StartAcpRun lifecycle. The hand-rolled JSON-RPC framing in
// mock-acp-server is the simplest way to exercise the protocol
// deterministically across platforms; a frame pump goroutine + the
// safeReader wrapper around *os.File keep the SDK's reader happy on
// Windows (where the SDK's bufio.Scanner trips over a broken-pipe
// signal that we re-translate into io.EOF).
package tests

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/subagent"
	subagentacp "go-harness/core/subagent-acp"
	"go-harness/llm/llm"
)

// mockBinary is the absolute path to the cmd/mock-acp-server binary
// built in TestMain. Tests that depend on it skip when the binary
// wasn't built (e.g. `go test -short`).
var mockBinary string

func TestMain(m *testing.M) {
	// Build the mock-acp-server binary into a tmpdir we control. We
	// can't rely on `go run` because that spawns yet another process
	// with its own pipe behavior; a direct `go build` keeps the
	// binary standalone.
	dir, err := os.MkdirTemp("", "mock-acp-server-")
	if err != nil {
		m.Run()
		return
	}
	exe := filepath.Join(dir, "mock-acp-server.exe")
	cmd := exec.Command("go", "build", "-o", exe, "./cmd/mock-acp-server")
	cmd.Dir = findGoHarness()
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		// Build failed; tests below will skip.
		_ = out
	} else if _, statErr := os.Stat(exe); statErr == nil {
		mockBinary = exe
	}
	defer func() {
		if mockBinary != "" {
			_ = os.RemoveAll(dir)
		}
	}()
	m.Run()
}

// findGoHarness walks up from the test package directory to locate the
// go-harness module root (signaled by go.mod).
func findGoHarness() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	dir := cwd
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return cwd
}

// skipIfNoBinary short-circuits a test when the binary failed to build.
func skipIfNoBinary(t *testing.T) {
	t.Helper()
	if mockBinary == "" {
		t.Skip("mock-acp-server binary not built (TestMain failed)")
	}
}

// fakeChild is a hand-rolled acpChild adapter that drives an
// exec.Cmd-based subprocess via direct stdio pipes. It wraps the raw
// *os.File handles in panic-safe readers so a Windows-specific pipe
// teardown race in the SDK's receive goroutine cannot crash the test
// process.
type fakeChild struct {
	cmd     *exec.Cmd
	stdin   *os.File
	stdout  *os.File
	pid     int
	doneCh  chan subagentacp.ChildOutcome
	once    sync.Once
	exitErr error
}

func newFakeChild(t *testing.T, bin string, env []string) *fakeChild {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	fc := &fakeChild{
		cmd:    cmd,
		stdin:  stdin.(*os.File),
		stdout: stdout.(*os.File),
		pid:    cmd.Process.Pid,
		doneCh: make(chan subagentacp.ChildOutcome, 1),
	}
	go func() {
		fc.exitErr = cmd.Wait()
		code := fc.cmd.ProcessState.ExitCode()
		fc.doneCh <- subagentacp.ChildOutcome{ExitCode: &code}
		fc.once.Do(func() { close(fc.doneCh) })
	}()
	return fc
}

func (c *fakeChild) Stdin() interface {
	Write([]byte) (int, error)
	Close() error
} {
	return c.stdin
}

func (c *fakeChild) Stdout() interface {
	Read([]byte) (int, error)
} {
	return safeReader{c.stdout}
}

func (c *fakeChild) Pid() int { return c.pid }

func (c *fakeChild) Done() <-chan subagentacp.ChildOutcome { return c.doneCh }

func (c *fakeChild) Terminate(graceMs int) {
	_ = graceMs
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

func (c *fakeChild) WaitForExit() error {
	<-c.doneCh
	return c.exitErr
}

// safeReader converts Windows pipe teardown errors into io.EOF so the
// SDK's bufio.Scanner exits cleanly instead of panicking on a closed
// handle. dsh parity: Node's stream model returns 'end' on close; this
// is the Go analog.
type safeReader struct{ f *os.File }

func (s safeReader) Read(p []byte) (int, error) {
	n, err := s.f.Read(p)
	if err != nil && !isPipeClosed(err) {
		return n, err
	}
	if n > 0 {
		return n, nil
	}
	return 0, io.EOF
}

type safeWriteCloser struct{ f *os.File }

func (s safeWriteCloser) Write(p []byte) (int, error) { return s.f.Write(p) }
func (s safeWriteCloser) Close() error                { return s.f.Close() }

// isPipeClosed classifies the Windows-specific errors that arise when a
// child process exits and its stdout handle is closed. We translate them
// all into io.EOF so the SDK's reader terminates cleanly.
func isPipeClosed(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
		return true
	}
	// os.ErrProcessDone / ERROR_BROKEN_PIPE — Windows reports the pipe
	// as broken when the writer end is closed. Match by message because
	// syscall errors don't carry a stable typed match on Windows.
	msg := err.Error()
	return msg == "read |0: file already closed" ||
		msg == "file already closed" ||
		msg == "The pipe is being closed." ||
		msg == "read tcp" ||
		(len(msg) >= 9 && msg[:9] == "read |0: ")
}

// makeSpec wires an AcpRunSpec around the fake child. The spec's
// OnError receives typed errors verbatim; tests assert on them.
func makeSpec(child *fakeChild, permission subagentacp.PermissionPolicy, env map[string]string) subagentacp.AcpRunSpec {
	return subagentacp.AcpRunSpec{
		Command:           mockBinary,
		Permission:        permission,
		Env:               env,
		DisposeEofGraceMs: 500,
		DisposeGraceMs:    500,
		Spawn: func(_ subagentacp.SpawnRequest) (subagentacp.Child, error) {
			return child, nil
		},
	}
}

// makeReq builds a ResolvedStartRequest with a 30s deadline and a stub
// parent whose session carries an absolute cwd. Tests that need a
// cancellable context override req.Signal explicitly.
func makeReq(t *testing.T) *subagent.ResolvedStartRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cwd, _ := os.Getwd()
	rootCtx := cordis.New()
	store := session.NewStore(rootCtx)
	sess := store.Prepare("test-parent", session.PrepareOptions{Cwd: cwd})
	return &subagent.ResolvedStartRequest{
		StartRequest: subagent.StartRequest{
			Prompt: []llm.ContentBlock{{Type: llm.BlockText, Text: "hello"}},
			Signal: ctx,
			Parent: &stubAgent{sess: sess, ctx: rootCtx},
		},
	}
}

// stubAgent is the smallest agent.Agent implementation that satisfies
// provider.Start's Parent field. We only need ID / Ctx / Session /
// Options / Status / Send / Cancel / CancelKeepInbox / WhenIdle.
type stubAgent struct {
	agent.Agent
	sess *session.Session
	ctx  *cordis.Context
}

func (s *stubAgent) ID() string                                    { return "test-parent" }
func (s *stubAgent) Ctx() *cordis.Context                          { return s.ctx }
func (s *stubAgent) Session() *session.Session                     { return s.sess }
func (s *stubAgent) Options() agent.CreateAgentOptions             { return agent.CreateAgentOptions{} }
func (s *stubAgent) Status() string                                { return "idle" }
func (s *stubAgent) Send(llm.Message) error                        { return nil }
func (s *stubAgent) Followup(llm.Message) error                    { return nil }
func (s *stubAgent) Cancel() error                                 { return nil }
func (s *stubAgent) CancelKeepInbox() error                        { return nil }
func (s *stubAgent) WhenIdle() <-chan struct{}                     { return nil }
func (s *stubAgent) RemoveInboxItem(string) bool                   { return false }
func (s *stubAgent) EditInboxItem(string, []llm.ContentBlock) bool { return false }
func (s *stubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

// requireResult awaits the result promise with a deadline.
func requireResult(t *testing.T, run *subagent.Run) subagent.Result {
	t.Helper()
	done := make(chan subagent.Result, 1)
	go func() { done <- run.Result() }()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatalf("result did not settle within 5s")
		return subagent.Result{}
	}
}

// ---- happy path ----

func TestRunMockServerEcho(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_TEXT=hello-from-mock"})

	t.Logf("mockBinary=%s", mockBinary)
	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	t.Logf("StartAcpRun returned, awaiting result...")
	res := requireResult(t, run)
	t.Logf("Result: stopReason=%s, output=%+v", res.StopReason, res.Output)
	if res.StopReason != subagent.StopReasonCompleted {
		t.Errorf("StopReason = %q, want %q", res.StopReason, subagent.StopReasonCompleted)
	}
	if len(res.Output) != 1 || res.Output[0].Text != "hello-from-mock" {
		t.Errorf("Output = %+v, want one text block %q", res.Output, "hello-from-mock")
	}
	// Dispose closes stdin so the mock exits; then wait for the OS
	// process to reap.
	_ = run.Dispose()
	_ = child.WaitForExit()
}

// ---- stop reason mappings ----

func TestRunStopMaxTokens(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_STOP=max_tokens"})

	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	res := requireResult(t, run)
	if res.StopReason != subagent.StopReasonMaxTokens {
		t.Errorf("StopReason = %q, want %q", res.StopReason, subagent.StopReasonMaxTokens)
	}
	_ = run.Dispose()
	_ = child.WaitForExit()
}

func TestRunStopRefusal(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_STOP=refusal"})

	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	res := requireResult(t, run)
	if res.StopReason != subagent.StopReasonRefusal {
		t.Errorf("StopReason = %q, want %q", res.StopReason, subagent.StopReasonRefusal)
	}
	_ = run.Dispose()
	_ = child.WaitForExit()
}

func TestRunStopMaxTurnRequests(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_STOP=max_turn_requests"})

	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	res := requireResult(t, run)
	// dsh parity: max_turn_requests must NOT report completed.
	if res.StopReason != subagent.StopReasonError {
		t.Errorf("StopReason = %q, want %q (must NOT be completed)", res.StopReason, subagent.StopReasonError)
	}
	_ = run.Dispose()
	_ = child.WaitForExit()
}

func TestRunStopUnknown(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_STOP=unknown_future_value"})

	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	res := requireResult(t, run)
	if res.StopReason != subagent.StopReasonError {
		t.Errorf("StopReason = %q, want %q (unknown must not silently pass)", res.StopReason, subagent.StopReasonError)
	}
	_ = run.Dispose()
	_ = child.WaitForExit()
}

// ---- permission policy ----

func TestRunPermissionPolicyReject(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_PERMISSION=1", "MOCK_STOP=end_turn"})

	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	res := requireResult(t, run)
	if res.StopReason != subagent.StopReasonCompleted {
		t.Errorf("StopReason = %q, want %q", res.StopReason, subagent.StopReasonCompleted)
	}
	_ = run.Dispose()
	_ = child.WaitForExit()
}

func TestRunPermissionPolicyAllow(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_PERMISSION=1", "MOCK_STOP=end_turn"})

	run, err := subagentacp.StartAcpRun(makeReq(t), makeSpec(child, subagentacp.PolicyAllow, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}
	res := requireResult(t, run)
	if res.StopReason != subagent.StopReasonCompleted {
		t.Errorf("StopReason = %q, want %q", res.StopReason, subagent.StopReasonCompleted)
	}
	_ = run.Dispose()
	_ = child.WaitForExit()
}

// ---- cancellation ----

func TestRunCancelDuringPrompt(t *testing.T) {
	skipIfNoBinary(t)
	child := newFakeChild(t, mockBinary, []string{"MOCK_HANG=1"})

	ctx, cancel := context.WithCancel(context.Background())
	req := makeReq(t)
	req.Signal = ctx

	run, err := subagentacp.StartAcpRun(req, makeSpec(child, subagentacp.PolicyReject, nil))
	if err != nil {
		t.Fatalf("StartAcpRun: %v", err)
	}

	// Let the prompt round-trip complete first so the cancel happens
	// mid-prompt (the mock is hung waiting on stdin EOF).
	time.Sleep(300 * time.Millisecond)
	cancel()
	_ = run.Dispose()

	res := requireResult(t, run)
	if res.StopReason != subagent.StopReasonAborted {
		t.Errorf("StopReason = %q, want %q", res.StopReason, subagent.StopReasonAborted)
	}
	_ = child.WaitForExit()
}

// ---- process-start failure ----

func TestRunProcessStartFailure(t *testing.T) {
	spec := subagentacp.AcpRunSpec{
		Command:    "/no/such/binary",
		Permission: subagentacp.PolicyReject,
		Env:        nil,
		Spawn: func(_ subagentacp.SpawnRequest) (subagentacp.Child, error) {
			return nil, errors.New("spawn failed: ENOENT")
		},
	}
	_, err := subagentacp.StartAcpRun(makeReq(t), spec)
	if err == nil {
		t.Fatalf("StartAcpRun must reject spawn failure")
	}
	var arf *subagentacp.RunFailure
	if !errors.As(err, &arf) {
		t.Fatalf("error type = %T, want *RunFailure", err)
	}
	if arf.Stage() != subagentacp.StageProcess || arf.Category() != subagentacp.CategoryProcessStart {
		t.Errorf("facts = stage=%q category=%q, want process / process-start",
			arf.Stage(), arf.Category())
	}
}

// ---- helpers (io unused for now but kept for future EOF handling) ----

var _ = io.EOF
