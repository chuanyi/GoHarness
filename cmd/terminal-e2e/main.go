// terminal-e2e is the in-process end-to-end harness for the PTY
// registry subsystem. It exercises the TerminalSessionService via a
// stub backend (no real PTY I/O -- that path is tested by the
// per-platform terminal-pty-* unit tests under CGO).
//
// Build: CGO_ENABLED=1 go build -o bin/terminal-e2e ./cmd/terminal-e2e
// Run:   ./bin/terminal-e2e [--scenario=N] [-v]
//
// Each scenario prints PASS/FAIL and exits 1 on the first failure;
// exit 0 on full success.

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go-harness/core/terminal"
)

// stubBackend is a controllable test backend (registry scenarios only;
// no real PTY I/O).
type stubBackend struct {
	typ      string
	mu       sync.Mutex
	sessions []*stubSession
	factory  func(spec terminal.TerminalBackendSpawnSpec) *stubSession
}

func newStubBackend(typ string) *stubBackend {
	return &stubBackend{
		typ: typ,
		factory: func(spec terminal.TerminalBackendSpawnSpec) *stubSession {
			return newStubSession(spec.SessionID, "stub ready")
		},
	}
}

func (b *stubBackend) Type() string { return b.typ }

func (b *stubBackend) Spawn(spec terminal.TerminalBackendSpawnSpec) (terminal.TerminalBackendSession, error) {
	s := b.factory(spec)
	b.mu.Lock()
	b.sessions = append(b.sessions, s)
	b.mu.Unlock()
	return s, nil
}

// stubSession is a fake TerminalBackendSession that settles sends
// with viewport "echo:<text>".
type stubSession struct {
	id     terminal.TerminalSessionID
	motd   string
	mu     sync.Mutex
	out    strings.Builder
	closed bool
}

func newStubSession(id terminal.TerminalSessionID, motd string) *stubSession {
	return &stubSession{id: id, motd: motd}
}

func (s *stubSession) Motd() string { return s.motd }
func (s *stubSession) PID() *int    { return nil }
func (s *stubSession) Status() terminal.TerminalSessionStatus {
	return terminal.RunningStatus()
}
func (s *stubSession) StartSend(req terminal.TerminalSendRequest) terminal.TerminalSendOperation {
	ch := make(chan terminal.TerminalSendResult, 1)
	s.mu.Lock()
	s.out.Reset()
	fmt.Fprintf(&s.out, "echo:%s", req.Text)
	viewport := s.out.String()
	s.mu.Unlock()
	ch <- terminal.TerminalSendResult{
		Viewport:      viewport,
		WaitReason:    terminal.WaitReasonStdinRead,
		SessionStatus: s.Status(),
	}
	close(ch)
	return &stubSendOp{done: ch}
}
func (s *stubSession) Read(req terminal.TerminalReadRequest) terminal.TerminalReadResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := s.out.String()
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
	return terminal.TerminalReadResult{
		Text:       strings.Join(page, "\n"),
		TotalLines: totalLines,
		LineBegin:  req.Offset,
		LineEnd:    req.Offset + len(page),
	}
}
func (s *stubSession) Signal(sig terminal.TerminalSignal) terminal.TerminalSignalResult {
	return terminal.TerminalSignalResult{Delivered: true, TargetPgid: 1}
}
func (s *stubSession) Close(reason string) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

type stubSendOp struct {
	done chan terminal.TerminalSendResult
}

func (o *stubSendOp) Done() <-chan terminal.TerminalSendResult { return o.done }
func (o *stubSendOp) ReadOutput() terminal.TerminalSendRead {
	return terminal.TerminalSendRead{Delta: "delta"}
}
func (o *stubSendOp) Cancel() bool  { return true }
func (o *stubSendOp) Settled() bool { return true }

var scenarios = []scenario{
	{"open-send-read-kill", scenarioOpenSendReadKill},
	{"concurrent-ptys", scenarioConcurrentPTYs},
	{"foreign-session-rejected", scenarioForeignSession},
	{"list-filters-owner", scenarioListFiltersOwner},
	{"abort-during-spawn", scenarioAbortDuringSpawn},
	{"concurrent-kill", scenarioConcurrentKill},
}

type scenario struct {
	name string
	fn   func() error
}

func main() {
	verbose := flag.Bool("v", false, "verbose output")
	only := flag.Int("scenario", -1, "run only this scenario index (-1 = all)")
	flag.Parse()

	failed := 0
	for i, s := range scenarios {
		if *only >= 0 && i != *only {
			continue
		}
		fmt.Printf("[%2d] %s ... ", i+1, s.name)
		if err := s.fn(); err != nil {
			fmt.Printf("FAIL: %v\n", err)
			failed++
		} else {
			fmt.Printf("PASS\n")
		}
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "%d scenario(s) failed\n", failed)
		os.Exit(1)
	}
	_ = verbose
}

func newSvc() *terminal.TerminalSessionService {
	return terminal.NewTerminalSessionServiceForTest()
}

func scenarioOpenSendReadKill() error {
	svc := newSvc()
	svc.RegisterBackend(newStubBackend("shell"))
	res, err := svc.Spawn("owner", terminal.TerminalSpawnRequest{Type: "shell"}, nil)
	if err != nil {
		return err
	}
	defer func() { _, _ = svc.Kill("owner", res.SessionID, "cleanup") }()

	op := svc.StartSend("owner", res.SessionID, terminal.TerminalSendRequest{Text: "hello", Submit: true})
	select {
	case r := <-op.Done():
		if !strings.Contains(r.Viewport, "echo:hello") {
			return fmt.Errorf("viewport: got %q", r.Viewport)
		}
	case <-time.After(5 * time.Second):
		return fmt.Errorf("timeout waiting for send")
	}
	rd, err := svc.Read("owner", res.SessionID, terminal.TerminalReadRequest{Count: 50})
	if err != nil {
		return err
	}
	if !strings.Contains(rd.Text, "echo:hello") {
		return fmt.Errorf("read viewport: got %q", rd.Text)
	}
	return nil
}

func scenarioConcurrentPTYs() error {
	svc := newSvc()
	svc.RegisterBackend(newStubBackend("shell"))
	r1, _ := svc.Spawn("owner", terminal.TerminalSpawnRequest{Type: "shell", Name: "alpha"}, nil)
	defer func() { _, _ = svc.Kill("owner", r1.SessionID, "x") }()
	r2, _ := svc.Spawn("owner", terminal.TerminalSpawnRequest{Type: "shell", Name: "beta"}, nil)
	defer func() { _, _ = svc.Kill("owner", r2.SessionID, "x") }()

	op1 := svc.StartSend("owner", r1.SessionID, terminal.TerminalSendRequest{Text: "A", Submit: true})
	op2 := svc.StartSend("owner", r2.SessionID, terminal.TerminalSendRequest{Text: "B", Submit: true})
	r1s := <-op1.Done()
	r2s := <-op2.Done()
	if !strings.Contains(r1s.Viewport, "A") || strings.Contains(r1s.Viewport, "B") {
		return fmt.Errorf("pty1 contaminated: %q", r1s.Viewport)
	}
	if !strings.Contains(r2s.Viewport, "B") || strings.Contains(r2s.Viewport, "A") {
		return fmt.Errorf("pty2 contaminated: %q", r2s.Viewport)
	}
	return nil
}

func scenarioForeignSession() error {
	svc := newSvc()
	svc.RegisterBackend(newStubBackend("shell"))
	r, _ := svc.Spawn("owner-1", terminal.TerminalSpawnRequest{Type: "shell"}, nil)
	defer func() { _, _ = svc.Kill("owner-1", r.SessionID, "x") }()

	op := svc.StartSend("foreign", r.SessionID, terminal.TerminalSendRequest{Text: "x"})
	<-op.Done()
	if got := svc.List("foreign"); len(got) != 0 {
		return fmt.Errorf("foreign owner should not see owner-1's session")
	}
	if _, err := svc.Read("foreign", r.SessionID, terminal.TerminalReadRequest{}); err == nil {
		return fmt.Errorf("foreign read should fail")
	}
	if _, err := svc.Signal("foreign", r.SessionID, terminal.SignalSIGINT); err == nil {
		return fmt.Errorf("foreign signal should fail")
	}
	if _, err := svc.Kill("foreign", r.SessionID, "x"); err == nil {
		return fmt.Errorf("foreign kill should fail")
	}
	return nil
}

func scenarioListFiltersOwner() error {
	svc := newSvc()
	svc.RegisterBackend(newStubBackend("shell"))
	if _, err := svc.Spawn("a", terminal.TerminalSpawnRequest{Type: "shell"}, nil); err != nil {
		return err
	}
	if _, err := svc.Spawn("a", terminal.TerminalSpawnRequest{Type: "shell", Name: "x"}, nil); err != nil {
		return err
	}
	if _, err := svc.Spawn("b", terminal.TerminalSpawnRequest{Type: "shell"}, nil); err != nil {
		return err
	}
	if got := len(svc.List("a")); got != 2 {
		return fmt.Errorf("a: got %d", got)
	}
	if got := len(svc.List("b")); got != 1 {
		return fmt.Errorf("b: got %d", got)
	}
	if got := len(svc.List("c")); got != 0 {
		return fmt.Errorf("c: got %d", got)
	}
	return nil
}

func scenarioAbortDuringSpawn() error {
	svc := newSvc()
	svc.RegisterBackend(newStubBackend("shell"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.Spawn("o", terminal.TerminalSpawnRequest{Type: "shell"}, ctx); err == nil {
		return fmt.Errorf("expected error on canceled spawn")
	}
	return nil
}

func scenarioConcurrentKill() error {
	svc := newSvc()
	svc.RegisterBackend(newStubBackend("shell"))
	r, _ := svc.Spawn("o", terminal.TerminalSpawnRequest{Type: "shell"}, nil)
	if _, err := svc.Kill("o", r.SessionID, "first"); err != nil {
		return err
	}
	_, err := svc.Kill("o", r.SessionID, "second")
	if err == nil {
		return fmt.Errorf("expected error on second kill")
	}
	te, ok := err.(*terminal.TerminalError)
	if !ok || te.Code != terminal.ErrCodeNoSession {
		return fmt.Errorf("expected NO_SESSION, got %v", err)
	}
	return nil
}
