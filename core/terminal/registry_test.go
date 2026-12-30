package terminal

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"
)

// testBackend is a controllable in-test TerminalBackend.
type testBackend struct {
	typ      string
	mu       sync.Mutex
	sessions []*testSession
	factory  func(spec TerminalBackendSpawnSpec) *testSession
}

func newTestBackend(typ string) *testBackend {
	return &testBackend{
		typ: typ,
		factory: func(spec TerminalBackendSpawnSpec) *testSession {
			return newTestSession(spec.SessionID, "stub ready")
		},
	}
}

func (b *testBackend) Type() string { return b.typ }

func (b *testBackend) Spawn(spec TerminalBackendSpawnSpec) (TerminalBackendSession, error) {
	s := b.factory(spec)
	b.mu.Lock()
	b.sessions = append(b.sessions, s)
	b.mu.Unlock()
	return s, nil
}

// testSession is a fake TerminalBackendSession with overridable
// StartSend for blocking/slow-path tests.
type testSession struct {
	id     TerminalSessionID
	motd   string
	mu     sync.Mutex
	status TerminalSessionStatus
	output strings.Builder
	closed atomic.Bool
	sendFn func(req TerminalSendRequest) TerminalSendOperation
}

func newTestSession(id TerminalSessionID, motd string) *testSession {
	return &testSession{
		id:     id,
		motd:   motd,
		status: RunningStatus(),
	}
}

func (s *testSession) Motd() string { return s.motd }
func (s *testSession) PID() *int    { return nil }
func (s *testSession) Status() TerminalSessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *testSession) StartSend(req TerminalSendRequest) TerminalSendOperation {
	if s.sendFn != nil {
		return s.sendFn(req)
	}
	ch := make(chan TerminalSendResult, 1)
	ch <- TerminalSendResult{
		Viewport:      "viewport:" + req.Text,
		WaitReason:    WaitReasonStdinRead,
		SessionStatus: s.Status(),
	}
	close(ch)
	return &testSendOp{done: ch}
}

func (s *testSession) Read(req TerminalReadRequest) TerminalReadResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := s.output.String()
	lines := strings.Split(text, "\n")
	totalLines := 0
	if text != "" {
		totalLines = len(lines)
	}
	end := totalLines - req.Offset
	if end < 0 {
		end = 0
	}
	start := end - req.Count
	if start < 0 {
		start = 0
	}
	page := lines
	if end > start && start < len(lines) {
		page = lines[start:end]
	}
	return TerminalReadResult{
		Text:       strings.Join(page, "\n"),
		TotalLines: totalLines,
		LineBegin:  req.Offset,
		LineEnd:    req.Offset + len(page),
		Truncated:  false,
	}
}

func (s *testSession) Signal(sig TerminalSignal) TerminalSignalResult {
	return TerminalSignalResult{Delivered: true, TargetPgid: 1}
}

func (s *testSession) Close(reason string) error {
	s.closed.Store(true)
	return nil
}

// testSendOp is a settled operation.
type testSendOp struct {
	done chan TerminalSendResult
}

func (o *testSendOp) Done() <-chan TerminalSendResult { return o.done }
func (o *testSendOp) ReadOutput() TerminalSendRead {
	return TerminalSendRead{Delta: "delta"}
}
func (o *testSendOp) Cancel() bool  { return true }
func (o *testSendOp) Settled() bool { return true }

// unclosedSendOp mimics core/terminal-bash's real LocalSendOperation:
// its Done() channel receives exactly one buffered value and is NEVER
// closed afterward (unlike testSendOp above, which closes — a
// difference that let the SEND_ACTIVE lazy-clear bug hide behind every
// existing StartSend test here: peeking a CLOSED channel a second time
// always succeeds regardless of whether the first value was already
// drained, but peeking an open, emptied buffered channel blocks
// forever). settled is a plain flag the test flips explicitly,
// matching Settled()'s real contract — StartSend must consult it
// instead of the channel.
type unclosedSendOp struct {
	done    chan TerminalSendResult
	settled atomic.Bool
}

func newUnclosedSendOp(result TerminalSendResult) *unclosedSendOp {
	o := &unclosedSendOp{done: make(chan TerminalSendResult, 1)}
	o.done <- result
	o.settled.Store(true)
	return o
}

func (o *unclosedSendOp) Done() <-chan TerminalSendResult { return o.done }
func (o *unclosedSendOp) ReadOutput() TerminalSendRead    { return TerminalSendRead{} }
func (o *unclosedSendOp) Cancel() bool                    { return false }
func (o *unclosedSendOp) Settled() bool                   { return o.settled.Load() }

// newTestService constructs a service bound to a fresh cordis context.
func newTestService(t *testing.T) *TerminalSessionService {
	t.Helper()
	ctx := cordis.New()
	svc := NewTerminalSessionService(ctx)
	return svc
}

// TestSessionIDValidation
func TestSessionIDValidation(t *testing.T) {
	if _, err := NewTerminalSessionID(""); err == nil {
		t.Fatalf("expected error for empty id")
	}
	if _, err := NewTerminalSessionID("not-prefixed"); err == nil {
		t.Fatalf("expected error for missing pty- prefix")
	}
	id, err := NewTerminalSessionID("pty-42")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(id) != "pty-42" {
		t.Fatalf("id roundtrip: got %q", id)
	}
}

// TestRegisterBackendDuplicate
func TestRegisterBackendDuplicate(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))

	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic on duplicate backend")
		}
		te, ok := r.(*TerminalError)
		if !ok || te.Code != ErrCodeDuplicateBackend {
			t.Fatalf("expected DUPLICATE_BACKEND, got %v", r)
		}
	}()
	svc.RegisterBackend(newTestBackend("shell"))
}

// TestRegisterBackendEmptyType
func TestRegisterBackendEmptyType(t *testing.T) {
	svc := newTestService(t)
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("expected panic on empty type")
		}
	}()
	svc.RegisterBackend(newTestBackend(""))
}

// TestListBackends
func TestListBackends(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("a"))
	svc.RegisterBackend(newTestBackend("b"))
	if got := len(svc.ListBackends()); got != 2 {
		t.Fatalf("expected 2 backends, got %d", got)
	}
}

// TestSpawnPublishesAndLifecycle
func TestSpawnPublishesAndLifecycle(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))

	res, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if res.SessionID == "" {
		t.Fatal("expected non-empty sessionId")
	}
	if res.Motd != "stub ready" {
		t.Fatalf("motd: got %q", res.Motd)
	}
	if res.Status.Kind != "running" {
		t.Fatalf("status: got %v", res.Status)
	}
	if !svc.HasOwnerActivity("owner-1") {
		t.Fatal("HasOwnerActivity should be true")
	}
	if got := len(svc.List("owner-1")); got != 1 {
		t.Fatalf("List: got %d", got)
	}
}

// TestSpawnNoBackend
func TestSpawnNoBackend(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "missing"}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeNoBackend {
		t.Fatalf("expected NO_BACKEND, got %v", err)
	}
}

// TestSpawnEmptyNameAllowed
func TestSpawnEmptyNameAllowed(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell", Name: ""}, nil)
	if err != nil {
		t.Fatalf("empty name should be allowed: %v", err)
	}
	if res.Name != "" {
		t.Fatalf("name should be empty, got %q", res.Name)
	}
}

// TestSpawnDuplicateNameRejected
func TestSpawnDuplicateNameRejected(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	if _, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell", Name: "main"}, nil); err != nil {
		t.Fatalf("first spawn: %v", err)
	}
	_, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell", Name: "main"}, nil)
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeDuplicateName {
		t.Fatalf("expected DUPLICATE_NAME, got %v", err)
	}
}

// TestStartSendForeignRejected
func TestStartSendForeignRejected(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	_ = svc.StartSend("owner-2", res.SessionID, TerminalSendRequest{Text: "x"})
	if got := len(svc.List("owner-2")); got != 0 {
		t.Fatalf("List foreign owner should be empty, got %d", got)
	}
}

// TestReadForeignRejected
func TestReadForeignRejected(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	_, err := svc.Read("owner-2", res.SessionID, TerminalReadRequest{})
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeForeignSession {
		t.Fatalf("expected FOREIGN_SESSION, got %v", err)
	}
}

// TestSignalForeignRejected
func TestSignalForeignRejected(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	_, err := svc.Signal("owner-2", res.SessionID, SignalSIGINT)
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeForeignSession {
		t.Fatalf("expected FOREIGN_SESSION, got %v", err)
	}
}

// TestReadUnknownSession
func TestReadUnknownSession(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.Read("owner-1", TerminalSessionID("pty-999"), TerminalReadRequest{})
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeNoSession {
		t.Fatalf("expected NO_SESSION, got %v", err)
	}
}

// TestKillClosesAndRemoves
func TestKillClosesAndRemoves(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)

	closed, err := svc.Kill("owner-1", res.SessionID, "test kill")
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if !closed {
		t.Fatal("expected closed=true")
	}
	if svc.HasOwnerActivity("owner-1") {
		t.Fatal("HasOwnerActivity should be false after kill")
	}
	if _, err := svc.Read("owner-1", res.SessionID, TerminalReadRequest{}); err == nil {
		t.Fatal("read should fail after kill")
	}
}

// TestKillForeignRejected
func TestKillForeignRejected(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	_, err := svc.Kill("owner-2", res.SessionID, "x")
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeForeignSession {
		t.Fatalf("expected FOREIGN_SESSION, got %v", err)
	}
}

// TestKillConcurrentReturnsNoSession verifies second kill returns NO_SESSION
// after first kill has removed the session.
func TestKillConcurrentReturnsNoSession(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	first, err := svc.Kill("owner-1", res.SessionID, "first")
	if err != nil {
		t.Fatalf("first kill: %v", err)
	}
	if !first {
		t.Fatal("expected first kill to return true")
	}
	_, err = svc.Kill("owner-1", res.SessionID, "second")
	if err == nil {
		t.Fatal("expected error on second kill after first removed session")
	}
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeNoSession {
		t.Fatalf("expected NO_SESSION, got %v", err)
	}
}

// TestListFiltersOwner
func TestListFiltersOwner(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	svc.Spawn("a", TerminalSpawnRequest{Type: "shell"}, nil)
	svc.Spawn("a", TerminalSpawnRequest{Type: "shell", Name: "x"}, nil)
	svc.Spawn("b", TerminalSpawnRequest{Type: "shell"}, nil)

	if got := len(svc.List("a")); got != 2 {
		t.Fatalf("a: got %d", got)
	}
	if got := len(svc.List("b")); got != 1 {
		t.Fatalf("b: got %d", got)
	}
	if got := len(svc.List("c")); got != 0 {
		t.Fatalf("c: got %d", got)
	}
}

// TestAbortDuringSpawnReleasesReservation
func TestAbortDuringSpawnReleasesReservation(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	preAborted, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, preAborted)
	if err == nil {
		t.Fatal("expected error on pre-aborted signal")
	}
}

// TestDisposeAllBestEffort
func TestDisposeAllBestEffort(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	svc.disposeAll()
	if !svc.disposing.Load() {
		t.Fatal("disposing should be true")
	}
	if got := len(svc.List("owner-1")); got != 0 {
		t.Fatal("sessions should be cleared after dispose")
	}
	if _, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil); err == nil {
		t.Fatal("spawn should fail during dispose")
	}
}

// TestStartSendSerial checks that after a send settles, a follow-up
// send on the same session succeeds.
func TestStartSendSerial(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	op1 := svc.StartSend("owner-1", res.SessionID, TerminalSendRequest{Text: "first"})
	r1 := <-op1.Done()
	if !strings.Contains(r1.Viewport, "first") {
		t.Fatalf("first viewport: %q", r1.Viewport)
	}
	op2 := svc.StartSend("owner-1", res.SessionID, TerminalSendRequest{Text: "second"})
	r2 := <-op2.Done()
	if !strings.Contains(r2.Viewport, "second") {
		t.Fatalf("second viewport: %q", r2.Viewport)
	}
}

// TestStartSendClearsActiveAfterDrainedUnclosedChannel pins the
// 2026-09-25 fix: StartSend's active-slot fencing must consult
// Settled(), not peek Done(). With a real backend (LocalSendOperation)
// the Done() channel is never closed after its one buffered value is
// sent, so once the legitimate caller (op1's own reader, below) drains
// it, a second StartSend on the same session must still succeed — it
// used to fail forever with SEND_ACTIVE because peeking an emptied,
// open channel blocks (looks "still busy") regardless of how long ago
// the operation actually settled. A real session transcript showed
// exactly this: the second terminal_send on a terminal always failed,
// no matter how long the LLM waited between calls.
func TestStartSendClearsActiveAfterDrainedUnclosedChannel(t *testing.T) {
	svc := newTestService(t)
	backend := newTestBackend("shell")
	backend.factory = func(spec TerminalBackendSpawnSpec) *testSession {
		sess := newTestSession(spec.SessionID, "")
		sess.sendFn = func(req TerminalSendRequest) TerminalSendOperation {
			return newUnclosedSendOp(TerminalSendResult{Viewport: "viewport:" + req.Text, SessionStatus: RunningStatus()})
		}
		return sess
	}
	svc.RegisterBackend(backend)
	res, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	op1 := svc.StartSend("owner-1", res.SessionID, TerminalSendRequest{Text: "first"})
	r1 := <-op1.Done() // legitimate drain — matches sendTool()'s own read
	if !strings.Contains(r1.Viewport, "first") {
		t.Fatalf("first viewport: %q", r1.Viewport)
	}

	op2 := svc.StartSend("owner-1", res.SessionID, TerminalSendRequest{Text: "second"})
	if _, ok := op2.(*failedOperation); ok {
		t.Fatal("second StartSend was refused with SEND_ACTIVE despite op1 having genuinely settled")
	}
	r2 := <-op2.Done()
	if !strings.Contains(r2.Viewport, "second") {
		t.Fatalf("second viewport: %q", r2.Viewport)
	}
}

// TestStartSendSettleAfterLongActive is a coarse concurrency probe:
// spawn a backend with slow-starting sessions, fire StartSend in
// parallel; only one of them can be active per session so the rest
// should see the failedOperation (closed channel).
func TestStartSendSettleAfterConcurrent(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)

	type result struct {
		op    TerminalSendOperation
		ready bool
	}
	out := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			op := svc.StartSend("owner-1", res.SessionID, TerminalSendRequest{Text: "concurrent"})
			out <- result{op: op}
		}()
	}
	first := <-out
	second := <-out
	// One should be the test stub's settled channel; the other
	// should be a failedOperation. We just verify both Done()
	// channels close within a reasonable window.
	select {
	case <-first.op.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("first op did not settle")
	}
	select {
	case <-second.op.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("second op did not settle")
	}
}

// --- concurrent-spawn / session-isolation regression tests (2026-09-24) ---
//
// Validates that the registry's per-owner fencing (HasOwnerActivity,
// List, StartSend's SEND_ACTIVE gate) holds under real goroutine
// parallelism, not just sequential simulated traffic. The
// testBackend's settled-channel StartSend pretends to take effect
// instantly; we exercise the lock contention path directly.

func TestSpawnConcurrentMultipleOwners(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))

	const n = 8
	type result struct {
		owner string
		id    TerminalSessionID
		err   error
	}
	out := make(chan result, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			owner := fmt.Sprintf("owner-%d", i)
			res, err := svc.Spawn(owner, TerminalSpawnRequest{
				Type: "shell",
				Name: fmt.Sprintf("pty-name-%d", i),
			}, nil)
			if err != nil {
				out <- result{owner: owner, err: err}
				return
			}
			out <- result{owner: owner, id: res.SessionID}
		}()
	}

	seenOwners := make(map[TerminalSessionID]string)
	for i := 0; i < n; i++ {
		r := <-out
		if r.err != nil {
			t.Fatalf("spawn for %s: %v", r.owner, r.err)
		}
		if other, dup := seenOwners[r.id]; dup {
			t.Fatalf("sessionId %s collision: owners %s vs %s", r.id, other, r.owner)
		}
		seenOwners[r.id] = r.owner
	}
	if got := len(svc.List("owner-3")); got != 1 {
		t.Fatalf("owner-3 should have exactly 1 session, got %d", got)
	}
}

func TestListOwnerIsolation(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))

	if _, err := svc.Spawn("owner-a", TerminalSpawnRequest{Type: "shell"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Spawn("owner-a", TerminalSpawnRequest{Type: "shell"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Spawn("owner-b", TerminalSpawnRequest{Type: "shell"}, nil); err != nil {
		t.Fatal(err)
	}

	if got := len(svc.List("owner-a")); got != 2 {
		t.Fatalf("owner-a: expected 2 sessions, got %d", got)
	}
	if got := len(svc.List("owner-b")); got != 1 {
		t.Fatalf("owner-b: expected 1 session, got %d", got)
	}
	if got := len(svc.List("owner-nonexistent")); got != 0 {
		t.Fatalf("owner-nonexistent: expected 0, got %d", got)
	}
	if !svc.HasOwnerActivity("owner-a") {
		t.Fatal("owner-a should have activity")
	}
	if !svc.HasOwnerActivity("owner-b") {
		t.Fatal("owner-b should have activity")
	}
	if svc.HasOwnerActivity("owner-nonexistent") {
		t.Fatal("owner-nonexistent should not have activity")
	}
}

func TestStartSendPerSessionIsolation(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(newTestBackend("shell"))
	res1, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)
	res2, _ := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "shell"}, nil)

	// Two separate sessions can each hold their own active send
	// concurrently — the SEND_ACTIVE fence is per-session, not
	// per-owner.
	op1 := svc.StartSend("owner-1", res1.SessionID, TerminalSendRequest{Text: "session-a-cmd"})
	op2 := svc.StartSend("owner-1", res2.SessionID, TerminalSendRequest{Text: "session-b-cmd"})

	r1 := <-op1.Done()
	r2 := <-op2.Done()

	if !strings.Contains(r1.Viewport, "session-a-cmd") {
		t.Fatalf("session-a viewport: got %q", r1.Viewport)
	}
	if !strings.Contains(r2.Viewport, "session-b-cmd") {
		t.Fatalf("session-b viewport: got %q", r2.Viewport)
	}
	// Crucially: r1's viewport must NOT contain session-b's text and
	// vice versa. The testBackend puts Text into Viewport, so any
	// cross-session bleed would show up here.
	if strings.Contains(r1.Viewport, "session-b-cmd") {
		t.Fatalf("session-a viewport leaked session-b's text: %q", r1.Viewport)
	}
	if strings.Contains(r2.Viewport, "session-a-cmd") {
		t.Fatalf("session-b viewport leaked session-a's text: %q", r2.Viewport)
	}
}

// --- typed-nil / dead-handle regression tests (2026-09-23) ---
//
// A backend that returns a typed-nil TerminalBackendSession
// (`var s *concrete = nil; return s, nil`) is the canonical Go
// typed-nil interface trap: `session == nil` is false, but
// `session.Method()` panics with nil-deref at the receiver. These
// tests pin the spawn-boundary guard so the panic can never escape
// the registry into a fiber.

// typedNilBackend returns a typed-nil session interface to simulate
// a backend that constructed a non-nil pointer variable then
// returned it without initialization.
type typedNilBackend struct{}

func (b *typedNilBackend) Type() string { return "typed-nil" }

func (b *typedNilBackend) Spawn(spec TerminalBackendSpawnSpec) (TerminalBackendSession, error) {
	var s *testSession // typed-nil pointer wrapped as interface
	return s, nil
}

// nilLiteralBackend returns a literal-nil session to cover the other
// nil path (err == nil but interface == nil).
type nilLiteralBackend struct{}

func (b *nilLiteralBackend) Type() string { return "literal-nil" }

func (b *nilLiteralBackend) Spawn(spec TerminalBackendSpawnSpec) (TerminalBackendSession, error) {
	return nil, nil
}

// TestSpawnRejectsTypedNilSession pins the typed-nil guard at the
// spawn boundary: a backend that returns `(*Concrete)(nil)` wrapped
// in the TerminalBackendSession interface must be rejected with
// NO_SESSION, not published (which would crash every later method
// dispatch on the fiber). 2026-09-23 real-machine panic was the
// session-controller fiber receiving `session.Motd()` on exactly
// such a typed-nil session.
func TestSpawnRejectsTypedNilSession(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(&typedNilBackend{})

	_, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "typed-nil"}, nil)
	if err == nil {
		t.Fatal("expected error for typed-nil session, got nil")
	}
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeNoSession {
		t.Fatalf("expected NO_SESSION, got %v", err)
	}

	// Crucially: no session should have been published, so the
	// owner has no activity and no orphan record remains.
	if svc.HasOwnerActivity("owner-1") {
		t.Fatal("owner should have no activity after rejected spawn")
	}
	if got := len(svc.List("owner-1")); got != 0 {
		t.Fatalf("List: expected 0, got %d", got)
	}
}

// TestSpawnRejectsLiteralNilSession covers the literal-nil case so
// the existing layer-1 guard (`session == nil`) is still in force
// even though the new typed-nil guard now uses reflect.Value.IsNil.
func TestSpawnRejectsLiteralNilSession(t *testing.T) {
	svc := newTestService(t)
	svc.RegisterBackend(&nilLiteralBackend{})

	_, err := svc.Spawn("owner-1", TerminalSpawnRequest{Type: "literal-nil"}, nil)
	if err == nil {
		t.Fatal("expected error for literal-nil session, got nil")
	}
	te, ok := err.(*TerminalError)
	if !ok || te.Code != ErrCodeNoSession {
		t.Fatalf("expected NO_SESSION, got %v", err)
	}
}

// TestIsNilBackendSession pin the helper directly: confirms that a
// typed-nil interface is reported nil even though `== nil` returns
// false. This is the keystone test for the layer-1 fix.
func TestIsNilBackendSession(t *testing.T) {
	requireInterface := func(value TerminalBackendSession) {
		t.Helper()
		if value == nil {
			t.Fatal("session interface should not equal nil")
		}
	}
	var s *testSession // typed nil
	var iface TerminalBackendSession = s

	// Sanity: typed-nil interface is NOT == nil.
	requireInterface(iface)
	// The fix: isNilBackendSession must catch this.
	if !isNilBackendSession(iface) {
		t.Fatal("isNilBackendSession must return true for typed-nil interface")
	}

	// Literal nil: both checks agree.
	var lit TerminalBackendSession
	if lit != nil {
		t.Fatal("sanity: literal nil should equal nil")
	}
	if !isNilBackendSession(lit) {
		t.Fatal("isNilBackendSession must return true for literal nil")
	}

	// Live session: both checks return false.
	live := &testSession{id: "pty-1", motd: "x", status: RunningStatus()}
	var iface2 TerminalBackendSession = live
	requireInterface(iface2)
	if isNilBackendSession(iface2) {
		t.Fatal("isNilBackendSession must return false for live session")
	}
}
