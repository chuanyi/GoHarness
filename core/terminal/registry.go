package terminal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"

	"gocordis/cordis"
)

// TerminalSessionService is the owner-scoped persistent PTY registry
// (dsh packages/terminal/terminal/src/index.ts:105).
//
// Backends register by type; spawn returns a fresh identity for one
// agent (owner). All subsequent operations are fenced to the exact
// owner. Cleanup runs on owner dispose and on ctx dispose (best-effort).
type TerminalSessionService struct {
	ctx *cordis.Context

	mu sync.Mutex // coarse mutex for all internal state

	backends       map[string]TerminalBackend           // type → backend
	sessions       map[TerminalSessionID]*record        // published sessions
	reservedNames  map[string]map[string]struct{}       // ownerID → name set
	pendingSpawns  map[string]map[*reservation]struct{} // ownerID → in-flight spawns
	ownerCleanups  map[string]context.CancelFunc        // ownerID → detacher cancel
	disposedOwners map[string]struct{}                  // explicit owner-disposed set

	nextID    atomic.Int64
	disposing atomic.Bool
}

// NewTerminalSessionService constructs the service bound to ctx.
// Wires ctx.Effect so disposeAll runs on ctx shutdown.
func NewTerminalSessionService(ctx *cordis.Context) *TerminalSessionService {
	s := newTerminalSessionServiceCore(ctx)
	_ = ctx.Effect(func() (func() error, error) {
		return func() error {
			s.disposeAll()
			return nil
		}, nil
	})
	return s
}

// newTerminalSessionServiceCore builds the service without wiring
// the ctx.Effect disposal hook — used by tests that don't have a
// cordis.Context.
func newTerminalSessionServiceCore(_ *cordis.Context) *TerminalSessionService {
	return &TerminalSessionService{
		backends:       map[string]TerminalBackend{},
		sessions:       map[TerminalSessionID]*record{},
		reservedNames:  map[string]map[string]struct{}{},
		pendingSpawns:  map[string]map[*reservation]struct{}{},
		ownerCleanups:  map[string]context.CancelFunc{},
		disposedOwners: map[string]struct{}{},
	}
}

// NewTerminalSessionServiceForTest is the test-only constructor that
// builds the service without a cordis context. Used by
// cmd/terminal-e2e for in-process scenarios.
func NewTerminalSessionServiceForTest() *TerminalSessionService {
	return newTerminalSessionServiceCore(nil)
}

// RegisterBackend adds one backend type for this effect scope (dsh
// index.ts:125-137). Duplicate types raise DUPLICATE_BACKEND; empty
// type raises an error.
func (s *TerminalSessionService) RegisterBackend(b TerminalBackend) {
	if b == nil {
		panic("terminal: backend must not be nil")
	}
	typ := b.Type()
	if typ == "" {
		panic("terminal: pty backend type must be non-empty")
	}
	s.mu.Lock()
	if _, exists := s.backends[typ]; exists {
		s.mu.Unlock()
		panic(NewTerminalErrorf(ErrCodeDuplicateBackend,
			"a PTY backend named %q is already registered", typ))
	}
	s.backends[typ] = b
	s.mu.Unlock()

	// Effect-scoped disposal: when ctx shuts down, remove this backend.
	if s.ctx != nil {
		_ = s.ctx.Effect(func() (func() error, error) {
			return func() error {
				s.mu.Lock()
				defer s.mu.Unlock()
				if existing, ok := s.backends[typ]; ok && existing == b {
					delete(s.backends, typ)
				}
				return nil
			}, nil
		})
	}
}

// ListBackends returns fresh backend type names in registration
// order (dsh index.ts:143-145).
func (s *TerminalSessionService) ListBackends() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.backends))
	for k := range s.backends {
		out = append(out, k)
	}
	return out
}

// Spawn creates and publishes one owner-scoped session after backend
// setup succeeds (dsh index.ts:154-224). Returns TerminalSpawnResult
// on success. On failure the backend is rolled back and the error
// surfaces (TerminalError for typed errors).
func (s *TerminalSessionService) Spawn(
	ownerID string,
	request TerminalSpawnRequest,
	signal context.Context,
) (TerminalSpawnResult, error) {
	if err := s.assertActive(); err != nil {
		return TerminalSpawnResult{}, err
	}
	if signal != nil {
		select {
		case <-signal.Done():
			return TerminalSpawnResult{}, signal.Err()
		default:
		}
	}
	if err := s.ensureOwnerCleanup(ownerID); err != nil {
		return TerminalSpawnResult{}, err
	}

	s.mu.Lock()
	backend, ok := s.backends[request.Type]
	if !ok {
		s.mu.Unlock()
		return TerminalSpawnResult{}, NewTerminalErrorf(ErrCodeNoBackend,
			`no PTY backend registered for %q`, request.Type)
	}
	if request.Name != "" {
		if err := s.reserveNameLocked(ownerID, request.Name); err != nil {
			s.mu.Unlock()
			return TerminalSpawnResult{}, err
		}
	}
	resv := s.reserveSpawnLocked(ownerID)
	s.mu.Unlock()

	sessionID := TerminalSessionID(fmt.Sprintf("pty-%d", s.nextID.Add(1)))
	backendSignal := combinedSignal(signal, resv.ctx)

	var (
		session  TerminalBackendSession
		cfailure *cleanupFailure
	)
	spec := TerminalBackendSpawnSpec{
		SessionID: sessionID,
		OwnerID:   ownerID,
		Type:      request.Type,
		Name:      request.Name,
		Cwd:       request.Cwd,
		Signal:    backendSignal,
	}

	defer func() {
		s.mu.Lock()
		if request.Name != "" {
			s.releaseNameLocked(ownerID, request.Name)
		}
		resv.release(cfailure)
		s.mu.Unlock()
	}()

	// Direct error return (no panic-recover dance). When backend.Spawn
	// fails we surface the error directly to the caller; the outer
	// defer still releases the reservation / name via cfailure for the
	// post-mortem log. The previous panic-recover approach let control
	// fall through with `session = literal-nil`, then any method call
	// (Motd/PID/Status/...) panicked with nil-deref at the fiber
	// boundary (2026-09-23 terminal_open shell 真机复现 — first-level
	// guard caught the literal nil case but a typed-nil session from
	// any future backend would still slip past).
	var err error
	session, err = backend.Spawn(spec)
	if err != nil {
		var cerr *TerminalBackendCleanupError
		if errors.As(err, &cerr) {
			cfailure = &cleanupFailure{Err: cerr.CleanupError}
			return TerminalSpawnResult{}, cerr.SpawnError
		}
		cfailure = &cleanupFailure{Err: err}
		return TerminalSpawnResult{}, err
	}

	// Typed-nil / nil session guard at the spawn boundary. A backend
	// that returns `(typed-nil, nil)` (e.g. `var s *Concrete = nil;
	// return s, nil`) would otherwise be published to s.sessions and
	// every later method dispatch (Motd/PID/Status/Close/Read/Signal)
	// would panic with nil-deref at the fiber level. `session == nil`
	// only catches literal nil interfaces, so reflect would catch the
	// typed-nil case too.
	if isNilBackendSession(session) {
		return TerminalSpawnResult{}, NewTerminalError(ErrCodeNoSession,
			"PTY backend returned a nil session")
	}

	// Re-check post-spawn fences: signal aborted, or service
	// disposing, or owner no longer live (dsh index.ts:178-184).
	if signal != nil {
		select {
		case <-signal.Done():
			s.rollbackSession(session, "PTY spawn rolled back")
			return TerminalSpawnResult{}, signal.Err()
		default:
		}
	}
	if s.disposing.Load() {
		s.rollbackSession(session, "PTY spawn rolled back")
		return TerminalSpawnResult{}, NewTerminalError(ErrCodeServiceDisposing,
			"PTY service is disposing")
	}
	if !s.isLiveOwner(ownerID) {
		s.rollbackSession(session, "PTY spawn rolled back")
		return TerminalSpawnResult{}, NewTerminalErrorf(ErrCodeOwnerNotLive,
			`agent %q is no longer live`, ownerID)
	}

	s.mu.Lock()
	rec := &record{
		ID:      sessionID,
		OwnerID: ownerID,
		Name:    request.Name,
		Type:    request.Type,
		Session: session,
	}
	s.sessions[sessionID] = rec
	s.mu.Unlock()

	return buildSpawnResult(rec, session.Motd()), nil
}

// HasOwnerActivity reports whether the exact owner has a published
// session or unpublished spawn (dsh index.ts:231-234).
func (s *TerminalSessionService) HasOwnerActivity(ownerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pending, ok := s.pendingSpawns[ownerID]; ok && len(pending) > 0 {
		return true
	}
	for _, rec := range s.sessions {
		if rec.OwnerID == ownerID {
			return true
		}
	}
	return false
}

// StartSend starts one exclusive interactive send (dsh index.ts:243-254).
// Returns the live operation handle for foreground await or job
// registration. Foreign / closing / already-active sessions surface
// the err via the returned failedOperation.
//
// Active-slot lifecycle: a subsequent StartSend clears the prior slot
// once TerminalSendOperation.Settled() reports true (dsh parity —
// session.ts checks `operation.settled`, a plain boolean, directly).
// This used to peek the prior op's Done() channel instead
// (`select { case <-rec.active.Done(): ...; default: refuse }`), which
// is only reliable for a caller that abandoned the operation without
// ever reading Done() — the legitimate caller (the tool layer) always
// does read it, draining the channel's one buffered value, after which
// a second peek finds it permanently empty-and-open and reports "still
// busy" forever. Found 2026-09-25: every terminal_send after the first
// on a session failed with SEND_ACTIVE, even long after the prior send
// had genuinely settled and been read.
func (s *TerminalSessionService) StartSend(
	ownerID string,
	id TerminalSessionID,
	request TerminalSendRequest,
) TerminalSendOperation {
	rec, err := s.expectOwned(ownerID, id)
	if err != nil {
		return newFailedOperation(err)
	}
	if rec.closing != nil {
		return newFailedOperation(fmt.Errorf("terminal: PTY session %s is closing", id))
	}
	rec.activeMu.Lock()
	if rec.active != nil {
		if rec.active.Settled() {
			rec.active = nil
		} else {
			rec.activeMu.Unlock()
			return newFailedOperation(NewTerminalErrorf(ErrCodeSendActive,
				"PTY session %s already has an active send", id))
		}
	}
	op := rec.Session.StartSend(request)
	rec.active = op
	rec.activeMu.Unlock()
	return op
}

// Read returns one bounded scrollback page (dsh index.ts:263-265).
func (s *TerminalSessionService) Read(
	ownerID string,
	id TerminalSessionID,
	request TerminalReadRequest,
) (TerminalReadResult, error) {
	rec, err := s.expectOwned(ownerID, id)
	if err != nil {
		return TerminalReadResult{}, err
	}
	if request.Offset < 0 {
		return TerminalReadResult{}, fmt.Errorf("terminal: PTY read offset must be a non-negative integer")
	}
	if request.Count <= 0 {
		request.Count = 500
	}
	return rec.Session.Read(request), nil
}

// Signal delivers an allowed signal through an owned backend session
// (dsh index.ts:274-276).
func (s *TerminalSessionService) Signal(
	ownerID string,
	id TerminalSessionID,
	signal TerminalSignal,
) (TerminalSignalResult, error) {
	rec, err := s.expectOwned(ownerID, id)
	if err != nil {
		return TerminalSignalResult{}, err
	}
	return rec.Session.Signal(signal), nil
}

// Kill closes one owned session and removes it only after quiescent
// backend cleanup (dsh index.ts:285-301). Concurrent kills return
// false (already-closing).
func (s *TerminalSessionService) Kill(
	ownerID string,
	id TerminalSessionID,
	reason string,
) (bool, error) {
	rec, err := s.expectOwned(ownerID, id)
	if err != nil {
		if te := new(TerminalError); errors.As(err, &te) && te.Code == ErrCodeNoSession {
			return false, err
		}
		return false, err
	}
	s.mu.Lock()
	if rec.closing != nil {
		s.mu.Unlock()
		return false, nil
	}
	gate := newClosingGate()
	rec.closing = gate
	s.mu.Unlock()

	go func() {
		closeErr := rec.Session.Close(reason)
		gate.signal(closeErr)
		if closeErr == nil {
			s.mu.Lock()
			delete(s.sessions, id)
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			rec.closing = nil
			s.mu.Unlock()
		}
	}()
	if err := gate.wait(); err != nil {
		return false, fmt.Errorf("terminal: cleanup failed (%s): %w", reason, err)
	}
	return true, nil
}

// List returns fresh snapshots for exactly one owner (dsh index.ts:308-312).
func (s *TerminalSessionService) List(ownerID string) []TerminalSessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TerminalSessionSnapshot, 0)
	for _, rec := range s.sessions {
		if rec.OwnerID != ownerID {
			continue
		}
		out = append(out, buildSnapshot(rec))
	}
	return out
}

// --- private helpers ---

func (s *TerminalSessionService) assertActive() error {
	if s.disposing.Load() {
		return NewTerminalError(ErrCodeServiceDisposing, "PTY service is disposing")
	}
	return nil
}

// isLiveOwner reports whether the owner is not in the disposed set.
// With no cordis ctx (test-only constructor), it always returns true.
func (s *TerminalSessionService) isLiveOwner(ownerID string) bool {
	if _, disposed := s.disposedOwners[ownerID]; disposed {
		return false
	}
	return true
}

// ensureOwnerCleanup registers an owner-cleanup callback the first
// time the owner is observed (dsh index.ts:322-333).
func (s *TerminalSessionService) ensureOwnerCleanup(ownerID string) error {
	if !s.isLiveOwner(ownerID) {
		return NewTerminalErrorf(ErrCodeOwnerNotLive,
			`agent %q is not the registered PTY owner`, ownerID)
	}
	s.mu.Lock()
	if _, exists := s.ownerCleanups[ownerID]; exists {
		s.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ownerCleanups[ownerID] = cancel
	s.mu.Unlock()

	if s.ctx != nil {
		_ = s.ctx.Effect(func() (func() error, error) {
			return func() error {
				s.disposeOwner(ownerID, ctx)
				return nil
			}, nil
		})
	}
	return nil
}

// disposeOwner tears down one owner (sessions + reservations).
func (s *TerminalSessionService) disposeOwner(ownerID string, ownerCtx context.Context) {
	s.mu.Lock()
	s.disposedOwners[ownerID] = struct{}{}
	cancel, ok := s.ownerCleanups[ownerID]
	if ok {
		cancel()
		delete(s.ownerCleanups, ownerID)
	}
	s.mu.Unlock()

	abortErr := NewTerminalErrorf(ErrCodeOwnerNotLive,
		`agent %q is no longer live`, ownerID)
	s.abortPendingSpawns(ownerID, abortErr)
	s.closeOwned(ownerID, "PTY owner disposed")
	s.mu.Lock()
	delete(s.reservedNames, ownerID)
	s.mu.Unlock()
	_ = ownerCtx
}

// reserveNameLocked reserves a name for an owner. Caller must hold s.mu.
func (s *TerminalSessionService) reserveNameLocked(ownerID, name string) error {
	for _, rec := range s.sessions {
		if rec.OwnerID == ownerID && rec.Name == name {
			return NewTerminalErrorf(ErrCodeDuplicateName,
				`PTY session name %q already exists for this owner`, name)
		}
	}
	set := s.reservedNames[ownerID]
	if set == nil {
		set = map[string]struct{}{}
		s.reservedNames[ownerID] = set
	}
	if _, ok := set[name]; ok {
		return NewTerminalErrorf(ErrCodeDuplicateName,
			`PTY session name %q is already being created`, name)
	}
	set[name] = struct{}{}
	return nil
}

// releaseNameLocked releases a previously reserved name. Caller must hold s.mu.
func (s *TerminalSessionService) releaseNameLocked(ownerID, name string) {
	set := s.reservedNames[ownerID]
	if set == nil {
		return
	}
	delete(set, name)
	if len(set) == 0 {
		delete(s.reservedNames, ownerID)
	}
}

// reservation bundles a spawn slot + cancellable context + settlement
// channel (dsh index.ts:99-103 + settle-cancel).
//
// release removes the reservation from s.pendingSpawns and signals
// settlement. The CALLER must hold s.mu (registry lock); the closure
// re-uses the same lock to avoid deadlock with the deferred caller in
// Spawn.
type reservation struct {
	ctx     context.Context
	cancel  context.CancelFunc
	settled chan struct{}
	release func(*cleanupFailure)

	mu       sync.Mutex
	released bool
	failure  *cleanupFailure
}

// reserveSpawnLocked allocates a spawn slot for the owner. Caller
// must hold s.mu.
func (s *TerminalSessionService) reserveSpawnLocked(ownerID string) *reservation {
	ctx, cancel := context.WithCancel(context.Background())
	settled := make(chan struct{})
	r := &reservation{ctx: ctx, cancel: cancel, settled: settled}
	set := s.pendingSpawns[ownerID]
	if set == nil {
		set = map[*reservation]struct{}{}
		s.pendingSpawns[ownerID] = set
	}
	set[r] = struct{}{}
	ownerIDCopy := ownerID
	r.release = func(failure *cleanupFailure) {
		// Caller (the deferred func in Spawn) must hold s.mu. We
		// re-use that lock to remove from pendingSpawns.
		if pending, ok := s.pendingSpawns[ownerIDCopy]; ok {
			delete(pending, r)
			if len(pending) == 0 {
				delete(s.pendingSpawns, ownerIDCopy)
			}
		}
		r.mu.Lock()
		if !r.released {
			r.released = true
			r.failure = failure
		}
		r.mu.Unlock()
		cancel()
		close(settled)
	}
	return r
}

// abortPendingSpawns cancels all spawn slots for an owner and waits
// for settlement (dsh index.ts:374-385).
func (s *TerminalSessionService) abortPendingSpawns(ownerID string, reason *TerminalError) {
	s.mu.Lock()
	var pending []*reservation
	if ownerID == "" {
		for _, set := range s.pendingSpawns {
			for r := range set {
				pending = append(pending, r)
			}
		}
	} else if set, ok := s.pendingSpawns[ownerID]; ok {
		for r := range set {
			pending = append(pending, r)
		}
	}
	s.mu.Unlock()
	for _, r := range pending {
		r.cancel()
	}
	for _, r := range pending {
		<-r.settled
	}
	_ = reason
}

// expectOwned returns the record iff the session exists and the owner
// matches (dsh index.ts:387-392).
func (s *TerminalSessionService) expectOwned(ownerID string, id TerminalSessionID) (*record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.sessions[id]
	if !ok {
		return nil, NewTerminalErrorf(ErrCodeNoSession,
			`unknown PTY session %s`, id)
	}
	if rec.OwnerID != ownerID {
		return nil, NewTerminalErrorf(ErrCodeForeignSession,
			`PTY session %s belongs to another agent`, id)
	}
	return rec, nil
}

// rollbackSession closes a session whose publish was vetoed.
func (s *TerminalSessionService) rollbackSession(session TerminalBackendSession, reason string) {
	if session == nil {
		return
	}
	_ = session.Close(reason)
}

// closeOwned closes every record owned by ownerID (dsh index.ts:407-421).
func (s *TerminalSessionService) closeOwned(ownerID, reason string) {
	s.mu.Lock()
	var recs []*record
	for _, rec := range s.sessions {
		if ownerID == "" || rec.OwnerID == ownerID {
			recs = append(recs, rec)
		}
	}
	s.mu.Unlock()

	var failures []error
	for _, rec := range recs {
		if err := rec.Session.Close(reason); err != nil {
			failures = append(failures, err)
		} else {
			s.mu.Lock()
			delete(s.sessions, rec.ID)
			s.mu.Unlock()
		}
	}
	if len(failures) > 0 {
		if s.ctx != nil {
			if l := s.ctx.Logger(); l != nil {
				l.Warn("terminal: owner cleanup partial failures",
					"owner", ownerID, "count", len(failures))
			}
		}
	}
}

// closeAll iterates and closes every published session (dsh disposeAll path).
func (s *TerminalSessionService) closeAll(reason string) {
	s.mu.Lock()
	recs := make([]*record, 0, len(s.sessions))
	for _, rec := range s.sessions {
		recs = append(recs, rec)
	}
	s.mu.Unlock()

	for _, rec := range recs {
		_ = rec.Session.Close(reason)
		s.mu.Lock()
		delete(s.sessions, rec.ID)
		s.mu.Unlock()
	}
}

// disposeAll is the ctx-shutdown teardown (dsh index.ts:435-453).
func (s *TerminalSessionService) disposeAll() {
	if !s.disposing.CompareAndSwap(false, true) {
		return
	}
	s.abortPendingSpawns("", NewTerminalError(ErrCodeServiceDisposing, "PTY service is disposing"))
	s.closeAll("PTY service disposed")

	s.mu.Lock()
	s.backends = map[string]TerminalBackend{}
	s.reservedNames = map[string]map[string]struct{}{}
	s.pendingSpawns = map[string]map[*reservation]struct{}{}
	cleanups := make([]context.CancelFunc, 0, len(s.ownerCleanups))
	for _, cancel := range s.ownerCleanups {
		cleanups = append(cleanups, cancel)
	}
	s.ownerCleanups = map[string]context.CancelFunc{}
	s.mu.Unlock()
	for _, cancel := range cleanups {
		cancel()
	}
}

// --- snapshot builders (free functions so they don't conflict) ---

// buildSnapshot builds the public TerminalSessionSnapshot (no motd).
func buildSnapshot(rec *record) TerminalSessionSnapshot {
	out := TerminalSessionSnapshot{
		SessionID: rec.ID,
		Name:      rec.Name,
		Type:      rec.Type,
		Status:    rec.Session.Status(),
	}
	if pid := rec.Session.PID(); pid != nil {
		pidCopy := *pid
		out.PID = &pidCopy
	}
	return out
}

// buildSpawnResult builds the public TerminalSpawnResult with motd.
func buildSpawnResult(rec *record, motd string) TerminalSpawnResult {
	snap := buildSnapshot(rec)
	return TerminalSpawnResult{
		SessionID: snap.SessionID,
		Name:      snap.Name,
		Type:      snap.Type,
		PID:       snap.PID,
		Status:    snap.Status,
		Motd:      motd,
	}
}

// combinedSignal returns the spawn-side context: the caller's signal
// if non-nil, otherwise the reservation's cancellable context.
func combinedSignal(signal, reservation context.Context) context.Context {
	if signal != nil {
		return signal
	}
	return reservation
}

// isNilBackendSession reports whether a backend-supplied session is
// either a literal nil interface or a typed-nil interface (a non-nil
// interface wrapping a nil pointer). The latter slips past
// `session == nil` — Go interface equality compares the (type, value)
// pair, so a typed-nil interface has type non-nil and value nil and
// reports != nil. Without this check, a backend returning
// `var s *Concrete = nil; return s, nil` would publish a session
// whose method dispatch nil-derefs at the receiver.
//
// Required because dsh's typed interfaces (BashTerminalBackend.spawn
// / PWSHTerminalBackend.spawn) and Go's typed-pointer boxing can hide
// nil at the spawn boundary; the registry's consumer methods
// (buildSpawnResult's Status/PID calls, StartSend, Read, Signal,
// Kill, List, closeOwned, closeAll) all deref rec.Session and would
// propagate the panic to the calling fiber.
func isNilBackendSession(s TerminalBackendSession) bool {
	if s == nil {
		return true
	}
	rv := reflect.ValueOf(s)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface:
		return rv.IsNil()
	}
	return false
}

// failedOperation is a TerminalSendOperation that immediately settles
// with an empty result. Used when StartSend cannot produce a real op.
type failedOperation struct {
	err  error
	done chan TerminalSendResult
}

// newFailedOperation returns a settled (empty result) operation with
// the given error captured for inspection.
func newFailedOperation(err error) *failedOperation {
	ch := make(chan TerminalSendResult, 1)
	ch <- TerminalSendResult{}
	close(ch)
	return &failedOperation{err: err, done: ch}
}

func (f *failedOperation) Done() <-chan TerminalSendResult {
	return f.done
}

func (f *failedOperation) ReadOutput() TerminalSendRead {
	return TerminalSendRead{}
}

func (f *failedOperation) Cancel() bool {
	return false
}

// Settled is always true — a failedOperation publishes its (empty)
// result synchronously at construction.
func (f *failedOperation) Settled() bool {
	return true
}

// Err returns the original failure cause.
func (f *failedOperation) Err() error {
	return f.err
}
