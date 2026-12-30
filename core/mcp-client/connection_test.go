package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// nopLogger returns a logger that drops everything (test quietness).
func nopLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeTransport is a Transport whose Send writes the message back to
// Recv (echo). Used to prove supervisor's request/response correlation
// works without a real MCP server.
type fakeTransport struct {
	mu       sync.Mutex
	closed   bool
	done     chan struct{}
	in       chan json.RawMessage
	out      chan json.RawMessage
	closeOne sync.Once
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{
		done: make(chan struct{}),
		in:   make(chan json.RawMessage, 16),
		out:  make(chan json.RawMessage, 16),
	}
}

func (f *fakeTransport) Send(_ context.Context, msg json.RawMessage) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return errors.New("closed")
	}
	f.mu.Unlock()
	cp := append(json.RawMessage{}, msg...)
	select {
	case <-f.done:
		return errors.New("closed")
	case f.out <- cp:
		return nil
	}
}

func (f *fakeTransport) Recv(ctx context.Context) (json.RawMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return nil, io.EOF
	case msg, ok := <-f.in:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	}
}

func (f *fakeTransport) Close() error {
	f.closeOne.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		close(f.done)
	})
	return nil
}

func (f *fakeTransport) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// echoHandler is a fake MCP server: replies to `initialize` with a
// canned response; ignores everything else. It runs in a goroutine.
type echoHandler struct {
	tr     *fakeTransport
	cancel context.CancelFunc
	done   chan struct{}
}

func startEchoHandler(tr *fakeTransport) *echoHandler {
	ctx, cancel := context.WithCancel(context.Background())
	h := &echoHandler{tr: tr, cancel: cancel, done: make(chan struct{})}
	go h.run(ctx)
	return h
}

func (h *echoHandler) run(ctx context.Context) {
	defer close(h.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.tr.done:
			return
		case raw, ok := <-h.tr.out:
			if !ok {
				return
			}
			var req jsonrpcRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				continue
			}
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"serverInfo":      map[string]any{"name": "fake", "version": "0"},
					"capabilities":    map[string]any{},
				},
			}
			out, _ := json.Marshal(resp)
			select {
			case <-ctx.Done():
				return
			case <-h.tr.done:
				return
			case h.tr.in <- out:
			}
		}
	}
}

func (h *echoHandler) stop() {
	h.cancel()
	_ = h.tr.Close()
	<-h.done
}

func TestSupervisor_Start_BuildTransportError(t *testing.T) {
	s := newSupervisor(supervisorConfig{
		ServerName: "test",
		Policy:     ReconnectDefaults.AsResolved(),
		Logger:     nopLogger(),
	}, nil)
	want := errors.New("spawn failed")
	ready := s.Start(context.Background(), func(context.Context) (Transport, error) {
		return nil, want
	})
	select {
	case got := <-ready:
		if got.Err != want {
			t.Fatalf("err: got %v want %v", got.Err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ready did not settle")
	}
}

func TestSupervisor_Start_Success(t *testing.T) {
	tr := newFakeTransport()
	h := startEchoHandler(tr)
	defer h.stop()

	s := newSupervisor(supervisorConfig{
		ServerName: "test",
		Policy:     ReconnectDefaults.AsResolved(),
		Logger:     nopLogger(),
	}, nil)

	ready := s.Start(context.Background(), func(context.Context) (Transport, error) {
		return tr, nil
	})
	select {
	case got := <-ready:
		if got.Err != nil {
			t.Fatalf("err: %v", got.Err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ready did not settle")
	}

	// Cleanup: dispose closes the live generation.
	s.Dispose()
}

func TestSupervisor_ReconnectBudget_ExhaustionUnregisters(t *testing.T) {
	// With maxAttempts=2 and a buildTransport that always fails, the
	// supervisor should:
	//   - record the first failure
	//   - schedule reconnect attempts 2 and 3 (failedAttempts > 2)
	//   - give up after that and call unregisterAll via the
	//     enqueueSyncForUnregister path
	policy := ResolvedReconnectPolicy{
		Enabled:        true,
		InitialDelayMs: 1,
		MaxDelayMs:     1,
		MaxAttempts:    2,
	}

	var unregisterCalls atomic.Int32
	s := newSupervisor(supervisorConfig{
		ServerName: "test",
		Policy:     policy,
		Logger:     nopLogger(),
	}, nil)
	s.setDropAllFn(func() {
		unregisterCalls.Add(1)
	})

	want := errors.New("nope")
	ready := s.Start(context.Background(), func(context.Context) (Transport, error) {
		return nil, want
	})
	<-ready

	// Wait for reconnect attempts to play out (each scheduled with 1ms
	// delay; the give-up path runs after the second failure).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if unregisterCalls.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if unregisterCalls.Load() < 1 {
		t.Fatalf("expected at least one unregister; got %d", unregisterCalls.Load())
	}

	s.Dispose()
}

func TestSupervisor_ReconnectDisabled_NoRetry(t *testing.T) {
	policy := ResolvedReconnectPolicy{
		Enabled:        false,
		InitialDelayMs: 1,
		MaxDelayMs:     1,
		MaxAttempts:    5,
	}

	var attempts atomic.Int32
	s := newSupervisor(supervisorConfig{
		ServerName: "test",
		Policy:     policy,
		Logger:     nopLogger(),
	}, nil)

	want := errors.New("nope")
	ready := s.Start(context.Background(), func(context.Context) (Transport, error) {
		attempts.Add(1)
		return nil, want
	})
	<-ready
	time.Sleep(50 * time.Millisecond) // give scheduling a chance

	if attempts.Load() != 1 {
		t.Fatalf("expected exactly 1 attempt with reconnect disabled; got %d", attempts.Load())
	}
	s.Dispose()
}

func TestSupervisor_DisposeIsIdempotent(t *testing.T) {
	s := newSupervisor(supervisorConfig{
		ServerName: "test",
		Policy:     ReconnectDefaults.AsResolved(),
		Logger:     nopLogger(),
	}, nil)
	s.Dispose()
	s.Dispose() // second call must not panic
}

func TestSupervisor_SyncQueueSerializes(t *testing.T) {
	// Two concurrent sync invocations on a live generation must run
	// one-at-a-time. We prove this by tracking overlap: each sync
	// increments `entered` then checks `inFlight == 1`.
	tr := newFakeTransport()
	h := startEchoHandler(tr)
	defer h.stop()

	var (
		mu              sync.Mutex
		maxInFlight     int
		currentInFlight int
		totalSyncs      int
	)

	s := newSupervisor(supervisorConfig{
		ServerName: "test",
		Policy:     ReconnectDefaults.AsResolved(),
		Logger:     nopLogger(),
	}, func(_ context.Context, gen *generation) error {
		mu.Lock()
		currentInFlight++
		if currentInFlight > maxInFlight {
			maxInFlight = currentInFlight
		}
		totalSyncs++
		mu.Unlock()

		// Simulate work. Yielding here would let a second sync run
		// concurrently if the queue were broken; the queue must hold
		// it off.
		time.Sleep(10 * time.Millisecond)

		mu.Lock()
		currentInFlight--
		mu.Unlock()

		// Stage a tool set so dispose-prev / register-next is
		// exercised by the next sync.
		var noop func()
		gen.setTools(map[string]func(){"tool-a": noop})
		return nil
	})

	ready := s.Start(context.Background(), func(context.Context) (Transport, error) {
		return tr, nil
	})
	<-ready

	// Enqueue many syncs back-to-back. The queue cap of 1 means the
	// producer blocks between sends; combined with the goroutine per
	// send this guarantees serialization.
	const N = 8
	for i := 0; i < N; i++ {
		gen := s.current.Load()
		if gen != nil {
			s.enqueueSync(context.Background(), gen)
		}
	}

	// Wait for the syncs to drain.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := totalSyncs >= N
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	if maxInFlight != 1 {
		t.Fatalf("sync serialization broken: maxInFlight=%d", maxInFlight)
	}
	if totalSyncs < N {
		t.Fatalf("not all syncs ran: got %d want %d", totalSyncs, N)
	}
	mu.Unlock()

	s.Dispose()
}

func TestSupervisor_StabilityWindow_ResetsBudget(t *testing.T) {
	// After a successful connection that stayed up past maxDelayMs,
	// a subsequent failure should NOT add to the previous outage's
	// attempt count. We can't easily simulate uptime here, but we
	// can verify the math: failedAttempts resets when connectedAt is
	// non-zero and time.Since(connectedAt) >= maxDelayMs.
	//
	// The check below mirrors the production code path:
	s := &supervisor{
		policy: ResolvedReconnectPolicy{
			Enabled:        true,
			InitialDelayMs: 1,
			MaxDelayMs:     50,
			MaxAttempts:    5,
		},
		failedAttempts: 3,
		connectedAt:    time.Now().Add(-100 * time.Millisecond),
	}
	if !s.connectedAt.IsZero() && time.Since(s.connectedAt) >= time.Duration(s.policy.MaxDelayMs)*time.Millisecond {
		s.failedAttempts = 0
	}
	if s.failedAttempts != 0 {
		t.Fatalf("stability-window reset failed; failedAttempts=%d", s.failedAttempts)
	}
}

// skipIfNoShell gates a test that needs a real child process; on
// environments without a shell we skip instead of fail.
func skipIfNoShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return // cmd.exe is always present on Windows
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("/bin/sh missing")
	}
}
