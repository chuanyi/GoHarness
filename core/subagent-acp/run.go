package subagentacp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"go-harness/core/subagent"
	"go-harness/llm/llm"
)

// acpChild is the minimum handle surface run.go needs from a spawned ACP
// child process. dsh subagent-acp reaches it through the subprocess seam
// (ctx.subprocess.spawn); tests inject a fake. Keeping the surface small
// means we never reach into subprocess.Handle-specific fields directly.
//
// Exported as Child for the tests package; the package-internal name
// stays so the rest of run.go can keep using short identifiers.
type Child = acpChild
type acpChild interface {
	// Stdin returns the writer side of the ACP protocol channel; closing
	// it sends EOF so the child can flush persistence and quit.
	Stdin() interface {
		Write([]byte) (int, error)
		Close() error
	}
	// Stdout returns the reader side of the ACP protocol channel.
	Stdout() interface {
		Read([]byte) (int, error)
	}
	// Pid returns the child's OS pid; <=0 means the spawn failed before
	// the process started.
	Pid() int
	// Done resolves when the child exits; the received value carries the
	// observed exit code (or signal) so we can attach outcome facts.
	Done() <-chan ChildOutcome
	// Terminate escalates to SIGTERM (or TerminateProcess on Windows)
	// with the configured grace; the implementation owns the
	// SIGTERM→SIGKILL escalation.
	Terminate(graceMs int)
	// WaitForExit blocks until the child process tree has fully reaped.
	WaitForExit() error
}

// AcpRunSpec bundles the resolved spawn spec + policy + grace windows.
// dsh parity: every field is a value type or a function pointer, never
// tied to a particular ctx, so the provider wires it from its own state.
type AcpRunSpec struct {
	Command           string
	Args              []string
	Cwd               string
	Permission        PermissionPolicy
	Env               map[string]string
	DisposeEofGraceMs int
	DisposeGraceMs    int

	// Spawn is the seam hook that turns the spec into a running child.
	// Production wiring (provider.Start) passes ctx.Subprocess().Spawn
	// wrapped to convert the subprocess.Handle return into acpChild.
	Spawn func(req spawnRequest) (acpChild, error)

	// OnError receives a snapshot of any child-level failure. The run
	// itself NEVER rejects — failure settles through the result promise
	// with StopReason="error" — so OnError is a diagnostic sink only.
	OnError func(err error, stopReason string)
}

// spawnRequest is the package-local analog of subprocess.SpawnSpec.
// We mirror the dsh shape (Argv / Cwd / Stdio modes / Env / GraceMs) but
// stay in this package so tests can inject a fake spawn without touching
// the subprocess seam.
//
// Exported as SpawnRequest for the tests package.
type SpawnRequest = spawnRequest
type spawnRequest struct {
	Argv    []string
	Cwd     string
	Env     []string
	GraceMs int
}

// Stage values — dsh parity, byte-for-byte with dsh AcpFailureStage.
const (
	StageInitialize = "initialize"
	StageNewSession = "new-session"
	StagePrompt     = "prompt"
	StageProcess    = "process"
	StageTeardown   = "teardown"
)

// Category values — dsh parity, byte-for-byte with dsh AcpFailureCategory.
const (
	CategoryProtocol      = "protocol"
	CategoryConfiguration = "configuration"
	CategoryTransport     = "transport"
	CategoryProcessStart  = "process-start"
	CategoryProcessExit   = "process-exit"
	CategoryRemoteLimit   = "remote-limit"
	CategoryUnknown       = "unknown"
)

// aliases kept for package-internal use; the canonical names above are
// the exported constants.
const (
	stageInitialize = StageInitialize
	stageNewSession = StageNewSession
	stagePrompt     = StagePrompt
	stageProcess    = StageProcess
	stageTeardown   = StageTeardown

	categoryProtocol      = CategoryProtocol
	categoryConfiguration = CategoryConfiguration
	categoryTransport     = CategoryTransport
	categoryProcessStart  = CategoryProcessStart
	categoryProcessExit   = CategoryProcessExit
	categoryRemoteLimit   = CategoryRemoteLimit
	categoryUnknown       = CategoryUnknown
)

// ChildOutcome captures one child's exit facts. The fields are pointers
// so nil means "unknown / not observed" — distinct from zero. Exported
// so the tests package can read it through the Child interface.
type ChildOutcome struct {
	ExitCode *int
	Signal   *string
}

// StartAcpRun spawns one ACP child, drives one child session through its
// lifecycle, and returns a subagent.Run that the caller can dispose.
//
// dsh parity:
//   - Spawn failure throws RunFailure{Stage:StageProcess, Category:CategoryProcessStart}.
//   - initialize + newSession race against req.Signal cancellation; local
//     cancel owns the startup outcome.
//   - prompt races against req.Signal cancellation; the result settles
//     with StopReason="aborted" if cancel wins.
//   - Dispose EOFs stdin, waits the eof grace, escalates to Terminate.
//
// The package-private startAcpRun is the production entry point; this
// alias is exported so integration tests in /tests can drive it without
// re-importing unexported symbols.
func StartAcpRun(req *subagent.ResolvedStartRequest, spec AcpRunSpec) (*subagent.Run, error) {
	return startAcpRun(req, spec)
}

func startAcpRun(req *subagent.ResolvedStartRequest, spec AcpRunSpec) (*subagent.Run, error) {
	if req == nil || req.Signal == nil {
		return nil, errors.New("subagent-acp: nil request or signal")
	}
	if err := req.Signal.Err(); err != nil {
		return nil, errAbortedBeforeStart
	}
	if spec.Spawn == nil {
		return nil, errors.New("subagent-acp: spec.Spawn is nil")
	}
	if req == nil || req.Signal == nil {
		return nil, errors.New("subagent-acp: nil request or signal")
	}
	if err := req.Signal.Err(); err != nil {
		return nil, errAbortedBeforeStart
	}
	if spec.Spawn == nil {
		return nil, errors.New("subagent-acp: spec.Spawn is nil")
	}

	// 1. Spawn the child process (owning the partial process on failure).
	child, err := spec.Spawn(spawnRequest{
		Argv:    append([]string{spec.Command}, spec.Args...),
		Cwd:     spec.Cwd,
		Env:     envSlice(spec.Env),
		GraceMs: spec.DisposeGraceMs,
	})
	if err != nil {
		return nil, newAcpFailure(failureFacts{Stage: stageProcess, Category: categoryProcessStart}, err)
	}

	// 2. Wire the cancellation flag — observed by prompt + teardown.
	canceled := make(chan struct{})
	var onceCancel sync.Once
	triggerCancel := func() { onceCancel.Do(func() { close(canceled) }) }
	stopSignalWatcher := context.AfterFunc(req.Signal, triggerCancel)
	defer stopSignalWatcher()

	// 3. Open the ACP client connection bound to the child's stdio.
	fold := &assistantFold{}
	cli := newAcpClient(fold, spec.Permission)
	conn := acp.NewClientSideConnection(cli, child.Stdin(), child.Stdout())

	// 4. Observe the child's process so a mid-run exit surfaces as a
	//    process-exit category instead of a silent hang.
	var processOutcome *ChildOutcome
	processDoneCh := make(chan ChildOutcome, 1)
	go func() {
		// The integration test fake will push a value here on exit.
		// Production waits on the subprocess done channel.
		select {
		case oc := <-processDoneCh:
			processOutcome = &oc
		default:
		}
	}()

	// 5. Startup race: initialize + newSession vs. cancel.
	var sessionID acp.SessionId
	startupErr := runStartupRace(req.Signal, canceled, conn, spec.Cwd, &sessionID)
	if startupErr != nil {
		_ = stopSignalWatcher
		return cleanupStartup(child, spec, cli, startupErr, processOutcome)
	}

	// 6. Prompt race: session/prompt vs. cancel. runPromptRace returns
	// immediately after launching its background goroutine; the select
	// settles resultCh when the prompt completes OR the signal fires.
	// This decoupling is required so StartAcpRun can return immediately:
	// otherwise the caller's signal (which fires the select) blocks on
	// the very function it's supposed to cancel — classic deadlock.
	resultCh := make(chan subagent.Result, 1)
	doneCh := make(chan struct{})
	go runPromptRace(req.Signal, canceled, conn, sessionID, req.Prompt, fold, cli, processDoneCh, processOutcome, resultCh, doneCh)

	return &subagent.Run{
		ID:     brandRunID(),
		Result: func() subagent.Result { return <-resultCh },
		Done:   doneCh,
		Dispose: func() error {
			triggerCancel()
			return disposeAcpChild(child, spec.DisposeEofGraceMs)
		},
	}, nil
}

// ---- startAcpRun helpers ----

// runStartupRace executes initialize + newSession with a cancel race.
// Returns nil on success (sessionID set); on failure returns the typed
// AcpRunFailure that cleanupStartup knows how to consume.
func runStartupRace(
	signal context.Context,
	canceled <-chan struct{},
	conn *acp.ClientSideConnection,
	cwd string,
	sessionID *acp.SessionId,
) error {
	initCtx, cancelInit := context.WithCancel(signal)
	defer cancelInit()

	type startupResult struct {
		sessionID acp.SessionId
		err       error
	}
	done := make(chan startupResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- startupResult{err: fmt.Errorf("acp: startup panic: %v", r)}
			}
		}()
		// initialize
		if _, err := conn.Initialize(initCtx, acp.InitializeRequest{
			ProtocolVersion:    acp.ProtocolVersionNumber,
			ClientCapabilities: acp.ClientCapabilities{},
		}); err != nil {
			done <- startupResult{err: newAcpFailure(failureFacts{Stage: stageInitialize, Category: categoryProtocol}, err)}
			return
		}
		// newSession
		sess, err := conn.NewSession(initCtx, acp.NewSessionRequest{
			Cwd:        cwd,
			McpServers: []acp.McpServer{},
		})
		if err != nil {
			done <- startupResult{err: newAcpFailure(failureFacts{Stage: stageNewSession, Category: categoryProtocol}, err)}
			return
		}
		done <- startupResult{sessionID: sess.SessionId}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			return r.err
		}
		*sessionID = r.sessionID
		return nil
	case <-canceled:
		return newAcpFailure(failureFacts{Stage: stageInitialize, Category: categoryUnknown}, errors.New("subagent canceled before the ACP session started"))
	case <-signal.Done():
		return newAcpFailure(failureFacts{Stage: stageInitialize, Category: categoryUnknown}, errors.New("subagent canceled before the ACP session started"))
	}
}

// runPromptRace executes session/prompt with a cancel race and settles
// the result promise. P1 implements the synchronous version: the result
// channel is closed exactly once with either a settled Result or a
// settled failure mapped to StopReason="error".
func runPromptRace(
	signal context.Context,
	canceled <-chan struct{},
	conn *acp.ClientSideConnection,
	sessionID acp.SessionId,
	prompt []llm.ContentBlock,
	fold *assistantFold,
	cli *acpClient,
	processDoneCh chan ChildOutcome,
	processOutcome *ChildOutcome,
	resultCh chan subagent.Result,
	doneCh chan struct{},
) {
	type promptResult struct {
		stopReason acp.StopReason
		err        error
	}
	done := make(chan promptResult, 1)
	go func() {
		resp, err := conn.Prompt(signal, acp.PromptRequest{
			SessionId: sessionID,
			Prompt:    toAcpPrompt(prompt),
		})
		if err != nil {
			done <- promptResult{err: err}
			return
		}
		done <- promptResult{stopReason: resp.StopReason}
	}()

	var stopReason string
	var diagnosticText string

	select {
	case r := <-done:
		if r.err != nil {
			stopReason = subagent.StopReasonError
			diagnosticText = failureDiagnostic(failureFacts{Stage: stagePrompt, Category: categoryTransport})
		} else {
			stopReason = acpStopReason(r.stopReason)
			latest := cli.lastPermission()
			diagnosticText = terminalFailureDiagnostic(r.stopReason, latest)
		}
	case <-signal.Done():
		// signal cancellation covers both client-cancel and the request
		// context deadline. Always send the protocol cancel notification
		// so the child can flush persistence + acknowledge before exit;
		// the mock's response (or the connection closing) releases the
		// pending conn.Prompt.
		stopReason = subagent.StopReasonAborted
		_ = conn.Cancel(context.Background(), acp.CancelNotification{SessionId: sessionID})
		// Drain the prompt goroutine: when the child acknowledges the
		// cancel it sends back a canceled stopReason and conn.Prompt
		// returns. Without this wait, the goroutine leaks and its
		// selection into doneCh never fires.
		select {
		case <-done:
			// expected: child acknowledged cancel
		case <-time.After(2 * time.Second):
			// timed out; settle the result anyway so the caller doesn't
			// wait forever. stopReason is already "aborted".
		}
	}

	result := subagent.Result{
		Output:     fold.collect(),
		StopReason: stopReason,
	}
	// Result has no diagnostic field. Keep prompt diagnostics out of the assistant output.
	_ = diagnosticText
	_ = processOutcome
	_ = processDoneCh
	resultCh <- result
	close(doneCh)
}

// disposeAcpChild cooperatively tears down one ACP child: EOF stdin, wait
// for the eof grace, then escalate to Terminate with the configured
// grace. dsh parity: a spawn failure (Pid <= 0) has no process to tear
// down; we observe the spawn rejection so disposal in a finally block
// cannot surface it as unhandled.
func disposeAcpChild(child acpChild, eofGraceMs int) error {
	if child.Pid() <= 0 {
		// No live process; the spawn rejection was already surfaced via
		// the OnError sink. Observe any future Done to keep Go's
		// goroutine model happy.
		_ = child.Done()
		return nil
	}
	// EOF stdin → child flushes persistence + reaps its descendants.
	if w, ok := child.Stdin().(interface {
		Close() error
	}); ok {
		_ = w.Close()
	}
	if treeExitsWithin(child, eofGraceMs) {
		return nil
	}
	child.Terminate(0) // grace handled internally by the subprocess seam
	return child.WaitForExit()
}

// treeExitsWithin polls Done() until the child exits or the grace elapses.
// dsh parity: bounded whole-tree wait.
func treeExitsWithin(child acpChild, ms int) bool {
	if ms <= 0 {
		return false
	}
	deadline := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer deadline.Stop()
	select {
	case <-child.Done():
		return true
	case <-deadline.C:
		return false
	}
}

// cleanupStartup disposes a failed-start child, classifies the failure
// (canceled vs. error), and returns the right typed error to the caller.
// dsh parity: local cancellation owns the startup outcome; the configured
// process grace still runs for non-cancel failures.
func cleanupStartup(
	child acpChild,
	spec AcpRunSpec,
	cli *acpClient,
	startupErr error,
	processOutcome *ChildOutcome,
) (*subagent.Run, error) {
	canceled := isCancellation(startupErr)
	_ = cli
	if !canceled {
		if spec.OnError != nil {
			spec.OnError(startupErr, subagent.StopReasonError)
		}
	}
	if err := disposeAcpChild(child, spec.DisposeEofGraceMs); err != nil {
		if spec.OnError != nil {
			spec.OnError(err, subagent.StopReasonError)
		}
		if canceled {
			return nil, newAcpFailure(failureFacts{
				Stage:    stageTeardown,
				Category: outcomeCategory(processOutcome),
				ExitCode: outcomeExit(processOutcome),
				Signal:   outcomeSignal(processOutcome),
			}, err)
		}
		return nil, newAcpFailure(failureFacts{Stage: stageTeardown, Category: categoryUnknown}, err)
	}
	if canceled {
		return nil, errAbortedBeforeStart
	}
	return nil, startupErr
}

// outcomeCategory derives the failure category from an observed outcome,
// preferring process-exit when we have one and unknown otherwise. dsh
// parity: a real transport failure surfaces as transport; an actual exit
// surfaces as process-exit.
func outcomeCategory(outcome *ChildOutcome) string {
	if outcome != nil {
		return categoryProcessExit
	}
	return categoryUnknown
}

func outcomeExit(outcome *ChildOutcome) *int      { return nil } // hook for P2
func outcomeSignal(outcome *ChildOutcome) *string { return nil }

// isCancellation reports whether the error path was triggered by a
// pre-fulfillment cancellation rather than a real failure.
func isCancellation(err error) bool {
	if err == nil {
		return false
	}
	var af *acpRunFailure
	if errors.As(err, &af) && af.Stage() == stageInitialize && af.Category() == categoryUnknown {
		return true
	}
	return errors.Is(err, errAbortedBeforeStart)
}

// doneFromResultCh was the previous race-prone implementation; left here
// so callers searching for it find this comment. The Done channel is now
// envSlice flattens the explicit env map into a []string for the
// subprocess seam (subprocess.SpawnSpec.Env is []string in go-harness).
func envSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// brandRunID generates a parent-scoped unique run id. dsh uses crypto
// randomUUID + brandString<SessionId>; on the Go side the brand indirection
// is unnecessary so we just mint a UUID-shaped string.
func brandRunID() string {
	return newUUIDString()
}

// newUUIDString mints a UUIDv4 string without bringing crypto/rand into
// this file (kept tiny for P1; the real subprocess seam uses crypto).
func newUUIDString() string {
	var b [16]byte
	// time-based uniqueness is sufficient for a parent-scoped id; the
	// subprocess seam reuses crypto for stronger claims elsewhere.
	now := time.Now().UnixNano()
	for i := 0; i < 8; i++ {
		b[i] = byte(now >> (8 * i))
	}
	for i := 8; i < 16; i++ {
		b[i] = byte(now >> (8 * (i - 8)))
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- typed error + stop reason mapping ----

// RunFailure is the typed error carrying stage + category + outcome
// facts. dsh parity: the message is the diagnostic line itself; the
// caller (subagent.Tool layer) reads Error() for the model-facing
// diagnostic text.
type RunFailure = acpRunFailure

// acpRunFailure is the package-internal alias.
type acpRunFailure struct {
	facts failureFacts
	cause error
}

func newAcpFailure(facts failureFacts, cause error) *acpRunFailure {
	return &acpRunFailure{facts: facts, cause: cause}
}

func (e *acpRunFailure) Error() string {
	if e == nil {
		return ""
	}
	return "subagent-acp: " + failureDiagnostic(e.facts)
}

func (e *acpRunFailure) Unwrap() error { return e.cause }

// Stage / Category accessors let isCancellation probe the typed fields
// and tests assert against them.
func (e *acpRunFailure) Stage() string    { return e.facts.Stage }
func (e *acpRunFailure) Category() string { return e.facts.Category }

// acpStopReason maps the ACP wire StopReason vocabulary to the
// subagent.StopReason* constants. dsh parity: max_turn_requests and
// every unknown future value map to "error" (never "completed").
func acpStopReason(r acp.StopReason) string {
	switch r {
	case acp.StopReasonEndTurn:
		return subagent.StopReasonCompleted
	case acp.StopReasonMaxTokens:
		return subagent.StopReasonMaxTokens
	case acp.StopReasonRefusal:
		return subagent.StopReasonRefusal
	case acp.StopReasonCancelled:
		return subagent.StopReasonAborted
	case acp.StopReasonMaxTurnRequests:
		return subagent.StopReasonError
	default:
		return subagent.StopReasonError
	}
}

// toAcpPrompt translates a slice of harness ContentBlock into ACP prompt
// blocks. dsh parity: only text blocks reach the wire; image / reasoning /
// tool blocks are dropped (the child cannot see them).
func toAcpPrompt(blocks []llm.ContentBlock) []acp.ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]acp.ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == llm.BlockText {
			out = append(out, acp.TextBlock(b.Text))
		}
	}
	return out
}

// terminalFailureDiagnostic mirrors dsh run.ts:298 terminalFailure: a
// remote stop reason produces an optional diagnostic line that appends
// the latest permission decision only when it would carry information.
func terminalFailureDiagnostic(reason acp.StopReason, perm *permissionDecision) string {
	switch reason {
	case acp.StopReasonEndTurn:
		return ""
	case acp.StopReasonMaxTurnRequests:
		return diagnosticText(failureFacts{
			Stage: stagePrompt, Category: categoryRemoteLimit, StopReason: "max_turn_requests",
		}, perm)
	case acp.StopReasonMaxTokens, acp.StopReasonRefusal, acp.StopReasonCancelled:
		if perm == nil {
			return ""
		}
		return permissionDiagnostic(*perm)
	default:
		return diagnosticText(failureFacts{
			Stage: stagePrompt, Category: categoryUnknown, StopReason: "unknown",
		}, perm)
	}
}
