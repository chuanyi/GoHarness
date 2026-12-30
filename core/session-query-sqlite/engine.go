// SqliteSessionQueryEngine owns one connection to the derived FTS5
// index and serves SearchSessions / SearchEvents calls. One instance
// per process; multiple goroutines serialize through a tail-of-promise
// gate (dsh parity _serialized()). Lifecycle hooks manage eager
// (startup) vs lazy (first-search) vs disabled (never) open phases.
//
// Reconciliation (read persistence, diff against indexed rows, write
// deltas) lives in reconcile.go. SQL query construction lives in
// query.go. This file is the bookkeeping + lifecycle glue.

package sessionquerysqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"reflect"
	"sync"

	"gocordis/cordis"

	"go-harness/core/session-persistence"
)

// Engine is the concrete SQLite-backed session-query service.
type Engine struct {
	ctx *cordis.Context
	cfg ResolvedConfig

	mu      sync.Mutex
	dbh     *sql.DB // closed by Close; nil after Close. renamed from db to avoid method shadowing.
	closed  bool
	closeCh chan struct{} // closed on Close() to unblock in-flight queries
	instID  string        // UUID used to bind cursors to this process

	// Generation bookkeeping (dsh parity).
	genMu              sync.Mutex
	globalGeneration   int64
	localGeneration    int64
	persistenceEpoch   int64
	lastPersistenceID  uintptr // pointer to *persistence.Store; 0 = unset
	hasLastPersistence bool
	hasObservedOnce    bool

	// The cap-1 serialized gate (dsh _serialized).
	tailMu sync.Mutex
	tail   chan struct{} // cap-1; held by the in-flight operation

	// Optional persistence binding (nil when sessionPersistence is not
	// mounted). Accessed under genMu.
	persistence *persistence.Store

	// The reconcile-job channel is owned by plugin.go (size 1, non-
	// blocking enqueue). The engine only consumes from it.

	readyOnce sync.Once
	readyErr  error
}

// NewEngine constructs an Engine bound to ctx with the validated cfg.
// The database is NOT opened until open() (or first search, depending
// on cfg.OpenAt).
func NewEngine(ctx *cordis.Context, cfg ResolvedConfig) *Engine {
	return &Engine{
		ctx:     ctx,
		cfg:     cfg,
		tail:    make(chan struct{}, 1),
		closeCh: make(chan struct{}),
		instID:  newInstanceID(),
	}
}

// SetPersistence injects the optional persistence.Store binding.
func (e *Engine) SetPersistence(p *persistence.Store) {
	e.genMu.Lock()
	e.persistence = p
	e.genMu.Unlock()
}

// Open opens the SQLite database lazily (one-shot). Idempotent.
func (e *Engine) Open() error {
	e.readyOnce.Do(func() {
		db, err := openSearchDatabase(e.cfg.Path, string(e.cfg.JournalMode))
		if err != nil {
			e.readyErr = err
			return
		}
		e.mu.Lock()
		e.dbh = db
		e.mu.Unlock()
		var gen int64
		row := db.QueryRow("SELECT global_generation FROM search_state WHERE singleton = 1")
		if err := row.Scan(&gen); err != nil {
			e.readyErr = fmt.Errorf("session-search: read global_generation: %w", err)
			return
		}
		e.genMu.Lock()
		e.globalGeneration = gen
		e.localGeneration = gen
		e.genMu.Unlock()
	})
	return e.readyErr
}

// Close shuts down the engine. Safe to call multiple times.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	db := e.dbh
	e.dbh = nil
	close(e.closeCh)
	e.mu.Unlock()
	// Drain the tail channel non-blockingly; serialized is the only
	// sender and we may close before any caller ever acquired it.
	select {
	case <-e.tail:
	default:
	}
	if db != nil {
		return db.Close()
	}
	return nil
}

// InstanceID returns the per-process cursor-binding UUID.
func (e *Engine) InstanceID() string { return e.instID }

// currentDB returns the live *sql.DB or the canonical closed error.
// Caller must have already passed the serialized gate.
func (e *Engine) currentDB() (*sql.DB, error) {
	e.mu.Lock()
	db := e.dbh
	e.mu.Unlock()
	if db == nil {
		return nil, indexClosedError()
	}
	return db, nil
}

// serialized runs operation under the cap-1 gate. Cancelable via
// closeCh (fires on Close()).
func (e *Engine) serialized(op func() error) error {
	e.tailMu.Lock()
	select {
	case e.tail <- struct{}{}:
		e.tailMu.Unlock()
	case <-e.closeCh:
		e.tailMu.Unlock()
		return indexClosedError()
	}
	defer func() {
		<-e.tail
	}()
	return op()
}

// Config returns the resolved config (used by tests + diagnostics).
func (e *Engine) Config() ResolvedConfig { return e.cfg }

// openOrClosed opens the database lazily and returns it or the canonical
// disabled / closed error.
func (e *Engine) openOrClosed() (*sql.DB, error) {
	if e.cfg.OpenAt == OpenAtNever {
		return nil, &SessionQueryError{
			Code:    CodeSearchDisabled,
			Message: "session search is disabled: this deployment configures the session-query index with openAt \"never\"",
		}
	}
	if err := e.Open(); err != nil {
		return nil, &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search SQLite index failed to open",
			Cause:   err,
		}
	}
	return e.currentDB()
}

// assertSearchEnabled rejects early when search is configured off.
func (e *Engine) assertSearchEnabled() error {
	if e.cfg.OpenAt == OpenAtNever {
		return &SessionQueryError{
			Code:    CodeSearchDisabled,
			Message: "session search is disabled: this deployment configures the session-query index with openAt \"never\"",
		}
	}
	return nil
}

// Context returns the cordis context (used by callers wiring effects).
func (e *Engine) Context() *cordis.Context { return e.ctx }

// persistencePointer extracts the underlying pointer address for a
// *persistence.Store. Used to detect pointer swaps that mean "the
// persistence backend was reloaded"; we do not dereference the
// pointer so we do not need to keep it alive.
func persistencePointer(p *persistence.Store) uintptr {
	if p == nil {
		return 0
	}
	v := reflect.ValueOf(p)
	if !v.IsValid() || v.Kind() != reflect.Pointer {
		return 0
	}
	return v.Pointer()
}

// newInstanceID returns a random 16-byte hex string.
func newInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0123456789abcdef0123456789abcdef"
	}
	return hex.EncodeToString(b[:])
}

// _ = context unused silences linter; kept for future async hooks.
var _ = context.Background
