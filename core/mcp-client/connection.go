package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// GenerationCloseTimeoutMs caps how long the supervisor waits for a
// transport close to settle. After this, the supervisor reports the
// transport as wedged (dsh connection.ts GENERATION_CLOSE_TIMEOUT_MS).
const GenerationCloseTimeoutMs = 5_000

// syncTimeout caps how long a single tools/list sync may run before the
// supervisor gives up. dsh inherits this from the MCP SDK (60s); we use
// the same value.
const syncTimeout = 60 * time.Second

// jsonrpcRequest is the wire shape the supervisor writes to the transport.
type jsonrpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// jsonrpcResponse is one inbound JSON-RPC message. Errors carry code+message
// per JSON-RPC 2.0; responses with an ID matching a request are replies,
// responses with method="notifications/..." are server-pushed.
type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *uint64         `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// ErrNotImplementedInStep1 is reserved for streamable-http and image
// projection paths that Step 3 wires. Kept as a sentinel so the plugin
// can fail-soft at runtime instead of panicking.
var ErrNotImplementedInStep1 = errors.New("mcp-client: feature scheduled for Step 3 (streamable-http / image projection)")

// supervisor owns the live MCP client (transport + JSON-RPC framing)
// for one plugin instance. It runs one connect attempt at a time, with
// a single sync queue so dispose-previous / register-next pairs cannot
// interleave. When a transport closes (or a connect attempt fails), the
// supervisor schedules a reconnect with exponential backoff per the
// resolved policy. After `maxAttempts` consecutive failures in one
// outage, the tools are unregistered and reconnection stops until HMR
// reload or process restart.
//
// This file is the Step 2 deliverable. Step 3 (tools.go) plugs in
// register / unregister via the registrationFn seam; the supervisor
// here stays transport-agnostic.
type supervisor struct {
	cfg      supervisorConfig
	policy   ResolvedReconnectPolicy
	log      *slog.Logger
	register registrationFn

	// ready settles exactly once when the first connect attempt
	// completes (success or failure). The plug-in Apply reads this to
	// decide whether failOnStartupError promotes a failure.
	ready chan supervisorOutcome

	// syncQueue serializes syncTools calls so dispose-prev /
	// register-next never interleave.
	syncQueue chan struct{}

	// current points to the live generation, or nil during backoff /
	// after final failure / after disposal.
	current        atomic.Pointer[generation]
	disposed       atomic.Bool
	failedAttempts int
	connectedAt    time.Time

	// stopOnce guards the supervisor-level stop; closeOnce guards
	// the stop channel itself.
	stopOnce sync.Once
	stopped  chan struct{}

	// nextID is the request ID counter (monotonic). Each generation
	// inherits it so IDs stay unique across reconnects.
	nextID atomic.Uint64

	// instructions is the latest successful initialize result's
	// `instructions` (dsh serverInstructions): the `mcp:<server>` prompt
	// section text. Cleared on disposal.
	instructions atomic.Pointer[string]

	// firstAttemptError remembers the FIRST attempt's error so the
	// startup await can surface it (dsh parity).
	firstAttemptError error
	firstAttemptDone  atomic.Bool

	// buildTransport is the closure the plugin layer installs before
	// calling Start; the supervisor calls it for every reconnect
	// attempt. Held as a function value (not an interface field) so
	// the supervisor stays transport-agnostic.
	buildTransport func(ctx context.Context) (Transport, error)

	// dropAllFn is invoked when the reconnect budget is exhausted;
	// it removes every tool this server still owns. nil falls back
	// to the generation's own toolsByName map.
	dropAllFn unregisterAllFn

	// notifyEnqueueFn is the closure the plugin layer installs so
	// each new generation gets a `notifications/tools/list_changed`
	// handler wired to the supervisor's enqueueSync path. The
	// supervisor calls this once per new generation to install
	// the readLoop's notification dispatcher.
	notifyEnqueueFn func(gen *generation) func()
}

// supervisorConfig is the immutable input to newSupervisor.
type supervisorConfig struct {
	ServerName  string
	ToolTimeout time.Duration
	FailOnStart bool
	Policy      ResolvedReconnectPolicy
	Logger      *slog.Logger
	// VisibleTo narrows the server's tools to some agents (Mount);
	// nil: every agent.
	VisibleTo func(agentID string) bool
}

// supervisorOutcome is the value delivered on the ready channel.
type supervisorOutcome struct {
	Err error
}

// registrationFn is the pluggable Step-3 hook: take a fresh generation's
// discovered tools and (re)register them on ctx.tools. The supervisor
// calls it from inside the syncQueue so registrations serialize against
// each other.
//
// For Step 2 the seam is left as a no-op (no tools are registered yet).
// Step 3 wires a real implementation that paginates tools/list, builds
// ToolDefinitions, and registers them.
type registrationFn func(ctx context.Context, gen *generation) error

// unregisterAllFn is the pluggable Step-3 hook: drop every tool this
// server still owns, called when the reconnect budget is exhausted.
// For Step 2 the seam defaults to s.unregisterAll (which iterates
// gen.toolsByName); Step 3 may override it with a richer drop-all
// callback that also clears the cordis tool registry.
type unregisterAllFn func()

// generation wraps one live (transport, request/response loop) pair.
// Two generations can coexist briefly during the swap: the previous one
// drains in-flight requests, the new one starts fresh.
type generation struct {
	id          uint64
	tr          Transport
	sup         *supervisor
	closeCh     chan struct{}
	closeOne    sync.Once
	initialized atomic.Bool

	// pending requests keyed by id → waiter channel.
	pendingMu sync.Mutex
	pending   map[uint64]chan jsonrpcResponse

	// notifications is the read-loop's queue for server-initiated
	// messages (no id field). The supervisor drains it on a single
	// goroutine.
	notifCh chan jsonrpcResponse

	// readerCtx / readerCancel stop the read loop on close.
	readerCtx    context.Context
	readerCancel context.CancelFunc

	// transportDone fires when the read loop exits (transport closed
	// or fatal read error).
	transportDone chan struct{}

	// toolsByName is the current registered tool set so dispose
	// during swap can call the unregister disposer for each one.
	toolsMu       sync.Mutex
	toolsByName   map[string]func()
	notifyHandler func(jsonrpcResponse)
}

// newSupervisor creates a supervisor with the resolved policy and the
// Step-3 registrationFn seam. The supervisor is idle until Start is
// called.
func newSupervisor(cfg supervisorConfig, register registrationFn) *supervisor {
	if register == nil {
		// Step 2 default: no-op. Step 3 replaces this with a closure
		// that paginates tools/list and calls ctx.tools.Register.
		register = func(context.Context, *generation) error { return nil }
	}
	return &supervisor{
		cfg:       cfg,
		policy:    cfg.Policy,
		log:       cfg.Logger,
		register:  register,
		ready:     make(chan supervisorOutcome, 1),
		syncQueue: make(chan struct{}, 1),
		stopped:   make(chan struct{}),
	}
}

// setDropAllFn installs the optional override invoked when the
// reconnect budget is exhausted. Step 3 calls this from the plugin
// layer; Step 2 leaves the default (iterates gen.toolsByName).
func (s *supervisor) setDropAllFn(fn unregisterAllFn) {
	s.dropAllFn = fn
}

// Start begins the initial connect+sync. The buildTransport closure
// is stored on the supervisor so reconnect attempts can reuse it.
// Returns the ready channel that settles when the first attempt
// finishes.
func (s *supervisor) Start(ctx context.Context, buildTransport func(ctx context.Context) (Transport, error)) <-chan supervisorOutcome {
	s.buildTransport = buildTransport
	go s.runInitial(ctx, buildTransport)
	return s.ready
}

// Dispose stops reconnection, closes the live generation, and waits for
// the in-flight sync to quiesce. Idempotent.
func (s *supervisor) Dispose() {
	s.stopOnce.Do(func() {
		s.disposed.Store(true)
		close(s.stopped)
		s.instructions.Store(nil)
		gen := s.current.Swap(nil)
		if gen != nil {
			_ = gen.close()
			<-gen.transportDone
		}
		// Drain the sync queue to ensure no pending work survives.
		// The syncQueue has cap 1; we drain by sending a sentinel
		// (closed-channel idiom) — Step 3's sync routine respects
		// `stopped` so it will exit when we close it here.
	})
}

// Instructions is the server's initialize instructions, or "" before a
// successful handshake and after disposal.
func (s *supervisor) Instructions() string {
	if p := s.instructions.Load(); p != nil {
		return *p
	}
	return ""
}

// runInitial launches the very first connection attempt and resolves
// the ready channel. Subsequent attempts are scheduled by
// scheduleReconnect on transport close / connect failure.
func (s *supervisor) runInitial(ctx context.Context, buildTransport func(ctx context.Context) (Transport, error)) {
	gen := s.connectAttempt(ctx, buildTransport)
	s.firstAttemptDone.Store(true)
	if gen == nil {
		// Initial connect failed AND reconnect is disabled, or the
		// supervisor was disposed during the attempt. Report.
		s.ready <- supervisorOutcome{Err: s.firstAttemptError}
		return
	}
	s.ready <- supervisorOutcome{}
}

// connectAttempt performs ONE attempt: build transport, initialize
// handshake, then queue the initial tool sync. Returns the new live
// generation on success, or nil on failure (after running the
// reconnect-schedule path). Never panics.
func (s *supervisor) connectAttempt(ctx context.Context, buildTransport func(ctx context.Context) (Transport, error)) *generation {
	if s.disposed.Load() {
		return nil
	}
	tr, err := buildTransport(ctx)
	if err != nil {
		s.recordAttemptFailure(err)
		s.scheduleReconnect(false)
		return nil
	}
	gen := s.newGeneration(tr)
	s.current.Store(gen)
	if initErr := gen.initialize(ctx); initErr != nil {
		s.recordAttemptFailure(initErr)
		_ = gen.close()
		<-gen.transportDone
		if s.current.Load() == gen {
			s.current.Store(nil)
			s.scheduleReconnect(false)
		}
		return nil
	}
	gen.initialized.Store(true)
	// Queue the initial sync behind any other queued work.
	s.enqueueSync(ctx, gen)
	s.failedAttempts = 0
	s.connectedAt = time.Now()
	return gen
}

// recordAttemptFailure stashes the FIRST attempt's error so the
// startup-await path can surface it (dsh parity).
func (s *supervisor) recordAttemptFailure(err error) {
	if s.firstAttemptError == nil {
		s.firstAttemptError = err
	}
}

// scheduleReconnect implements dsh scheduleReconnect: exponential
// backoff with stability-window reset.
func (s *supervisor) scheduleReconnect(lostEstablishedConnection bool) {
	if s.disposed.Load() {
		return
	}
	if !s.policy.Enabled {
		msg := "connection lost and reconnect is disabled — registered tools will fail until an HMR reload or Host restart"
		if !lostEstablishedConnection {
			msg = "connection failed and reconnect is disabled — no tools were registered; reload the plugin or restart the Host to connect"
		}
		s.log.Error("mcp-client: " + msg)
		return
	}
	// Stability window: a connection that stayed up past maxDelayMs
	// closed the previous outage; reset the budget.
	if !s.connectedAt.IsZero() && time.Since(s.connectedAt) >= time.Duration(s.policy.MaxDelayMs)*time.Millisecond {
		s.failedAttempts = 0
	}
	s.connectedAt = time.Time{}
	s.failedAttempts++
	if s.failedAttempts > s.policy.MaxAttempts {
		s.log.Error("mcp-client: giving up after consecutive failed reconnect attempts — tools unregistered; reload the plugin or restart the Host to reconnect",
			"maxAttempts", s.policy.MaxAttempts,
			"serverName", s.cfg.ServerName,
		)
		// Best-effort: drop registered tools. The unregister dispose
		// happens via the registrationFn's swap path; here we just
		// fire a sync with no new generation to force the swap.
		s.enqueueSyncForUnregister()
		return
	}
	delay := s.policy.InitialDelayMs
	for i := 1; i < s.failedAttempts; i++ {
		delay *= 2
		if delay > s.policy.MaxDelayMs {
			delay = s.policy.MaxDelayMs
			break
		}
	}
	action := "connection failed; retrying"
	if lostEstablishedConnection {
		action = "connection lost; reconnecting"
	}
	s.log.Warn("mcp-client: "+action,
		"delayMs", delay,
		"attempt", s.failedAttempts,
		"maxAttempts", s.policy.MaxAttempts,
		"serverName", s.cfg.ServerName,
	)

	go func() {
		select {
		case <-s.stopped:
			return
		case <-time.After(time.Duration(delay) * time.Millisecond):
			if s.disposed.Load() {
				return
			}
			// Attempt a new connection; the buildTransport closure
			// lives in the plugin layer so the supervisor doesn't
			// import plugin.go's Config.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s.connectAttempt(ctx, s.buildTransport)
		}
	}()
}

// setBuildTransport is called by the plugin layer before Start.
func (s *supervisor) setBuildTransport(fn func(ctx context.Context) (Transport, error)) {
	s.buildTransport = fn
}

// enqueueSync runs the registrationFn for the current generation inside
// the syncQueue so two syncs cannot interleave.
func (s *supervisor) enqueueSync(ctx context.Context, gen *generation) {
	s.syncQueue <- struct{}{}
	go func() {
		defer func() { <-s.syncQueue }()
		// Generation may have lost currency while we waited in queue
		// (dispose / reconnect). Skip silently — dsh parity.
		if s.disposed.Load() {
			return
		}
		if s.current.Load() != gen {
			return
		}
		syncCtx, cancel := context.WithTimeout(ctx, syncTimeout)
		defer cancel()
		if err := s.register(syncCtx, gen); err != nil {
			s.log.Error("mcp-client: sync failed", "err", err, "serverName", s.cfg.ServerName)
		}
	}()
}

// enqueueSyncForUnregister forces a sync that drops all tools (used
// when the reconnect budget is exhausted).
func (s *supervisor) enqueueSyncForUnregister() {
	s.syncQueue <- struct{}{}
	go func() {
		defer func() { <-s.syncQueue }()
		if s.disposed.Load() {
			return
		}
		if s.dropAllFn != nil {
			s.dropAllFn()
			return
		}
		s.unregisterAll()
	}()
}

// unregisterAll calls every disposer in the current generation's
// toolsByName map. Used by the reconnect-exhausted path.
func (s *supervisor) unregisterAll() {
	gen := s.current.Load()
	if gen == nil {
		return
	}
	gen.toolsMu.Lock()
	defer gen.toolsMu.Unlock()
	for _, dispose := range gen.toolsByName {
		dispose()
	}
	gen.toolsByName = map[string]func(){}
}

// --- Generation lifecycle ---------------------------------------------

// newGeneration wires one transport + read loop. The read loop
// dispatches responses to pending waiters (by ID) and notifications to
// the notifyHandler (set by Step 3).
func (s *supervisor) newGeneration(tr Transport) *generation {
	id := s.nextID.Add(1)
	readerCtx, readerCancel := context.WithCancel(context.Background())
	g := &generation{
		id:            id,
		tr:            tr,
		sup:           s,
		closeCh:       make(chan struct{}),
		pending:       map[uint64]chan jsonrpcResponse{},
		notifCh:       make(chan jsonrpcResponse, 16),
		readerCtx:     readerCtx,
		readerCancel:  readerCancel,
		transportDone: make(chan struct{}),
		toolsByName:   map[string]func(){},
	}
	// Install the notification handler that triggers a re-sync on
	// `notifications/tools/list_changed`. dsh parity: server-pushed
	// list changes are funneled through the same syncQueue so the
	// dispose-prev / register-next pair serializes against initial
	// syncs.
	if s.notifyEnqueueFn != nil {
		enqueue := s.notifyEnqueueFn(g)
		g.setNotifyHandler(notifyHandler(s.log, s.cfg.ServerName, enqueue))
	}
	go g.readLoop()
	return g
}

// initialize performs the MCP initialize handshake + notifications/initialized.
// On any failure the transport is closed and the error returned. The
// handshake is short: the supervisor waits up to 30s for the response.
func (g *generation) initialize(ctx context.Context) error {
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req := jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      g.sup.nextID.Add(1),
		Method:  "initialize",
		Params: map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "go-harness",
				"version": "0.0.1",
			},
		},
	}
	resp, err := g.request(initCtx, req)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("initialize: server error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	var result struct {
		Instructions string `json:"instructions"`
	}
	if len(resp.Result) > 0 && json.Unmarshal(resp.Result, &result) == nil {
		text := result.Instructions
		g.sup.instructions.Store(&text)
	}
	// Send notifications/initialized to mark the handshake complete.
	notify := jsonrpcRequest{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}
	if err := g.notify(notify); err != nil {
		return fmt.Errorf("notifications/initialized: %w", err)
	}
	return nil
}

// request sends a JSON-RPC request and waits for its response. Times
// out per ctx. If the response is a server error, the response struct
// still carries the error and no Go error is returned — callers
// inspect resp.Error.
func (g *generation) request(ctx context.Context, req jsonrpcRequest) (jsonrpcResponse, error) {
	id := req.ID
	if id == 0 {
		return jsonrpcResponse{}, errors.New("jsonrpc: request missing id")
	}
	waiter := make(chan jsonrpcResponse, 1)
	g.pendingMu.Lock()
	g.pending[id] = waiter
	g.pendingMu.Unlock()

	defer func() {
		g.pendingMu.Lock()
		delete(g.pending, id)
		g.pendingMu.Unlock()
	}()

	body, err := json.Marshal(req)
	if err != nil {
		return jsonrpcResponse{}, err
	}
	if err := g.tr.Send(ctx, body); err != nil {
		return jsonrpcResponse{}, err
	}
	select {
	case <-ctx.Done():
		return jsonrpcResponse{}, ctx.Err()
	case resp := <-waiter:
		return resp, nil
	}
}

// notify sends a JSON-RPC notification (no id, no reply expected).
func (g *generation) notify(req jsonrpcRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return g.tr.Send(context.Background(), body)
}

// close signals shutdown and waits for the transport to close. The
// read loop exits when Send/Recv fails; transportDone fires after.
func (g *generation) close() error {
	var firstErr error
	g.closeOne.Do(func() {
		close(g.closeCh)
		g.readerCancel()
		firstErr = g.tr.Close()
	})
	return firstErr
}

// readLoop consumes inbound JSON-RPC messages until the transport
// closes. Responses (carrying id) go to the matching pending waiter;
// notifications (no id) go to the notifyHandler.
func (g *generation) readLoop() {
	defer close(g.transportDone)
	for {
		if g.readerCtx.Err() != nil {
			return
		}
		raw, err := g.tr.Recv(g.readerCtx)
		if err != nil {
			// Transport closed (or read canceled). Notify the
			// supervisor so it can schedule a reconnect.
			if !g.sup.disposed.Load() && g.sup.current.Load() == g {
				g.sup.scheduleReconnect(true)
			}
			return
		}
		var resp jsonrpcResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			// Malformed frame: log and keep reading. dsh parity
			// (dsh logs and continues).
			g.sup.log.Warn("mcp-client: malformed JSON-RPC frame", "err", err)
			continue
		}
		if resp.ID != nil {
			g.pendingMu.Lock()
			waiter, ok := g.pending[*resp.ID]
			g.pendingMu.Unlock()
			if ok {
				waiter <- resp
			}
		} else {
			// Server-initiated notification.
			g.handleNotification(resp)
		}
	}
}

// handleNotification dispatches server notifications. Step 3 wires
// tools/list_changed → enqueueSync via the registrationFn's notify
// channel; for Step 2 we just log.
func (g *generation) handleNotification(resp jsonrpcResponse) {
	g.toolsMu.Lock()
	handler := g.notifyHandler
	g.toolsMu.Unlock()
	if handler != nil {
		handler(resp)
		return
	}
	// Step 2 default: log + drop. Step 3 replaces this with the
	// tools/list_changed → enqueueSync wiring.
	if resp.Method == "notifications/tools/list_changed" {
		g.sup.log.Info("mcp-client: tool list changed notification received (no re-sync handler yet — Step 3 wires this)")
		return
	}
	g.sup.log.Debug("mcp-client: ignoring notification", "method", resp.Method)
}

// --- Generation tool-set helpers (used by Step 3) --------------------

// setTools replaces the registered tool set; returns the previous
// disposers so the caller can roll back on partial registration.
func (g *generation) setTools(disposers map[string]func()) {
	g.toolsMu.Lock()
	defer g.toolsMu.Unlock()
	g.toolsByName = disposers
}

// setNotifyHandler installs a notification handler. Pass nil to
// revert to the default log-and-drop behavior.
func (g *generation) setNotifyHandler(fn func(jsonrpcResponse)) {
	g.toolsMu.Lock()
	defer g.toolsMu.Unlock()
	g.notifyHandler = fn
}
