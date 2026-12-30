// Package sessionprojectioncache is the Go port of
// @deepseek-ai/dsh-session-projection-cache: the persisted checkpoint
// cache for the projection registry. One record per session on the
// `session_projcache` storage domain; the registry's checkpoint cut is
// written at three mandatory points (session creation, turn/end, session
// disposal) plus a configurable count throttle between them.
//
// Design notes (vs dsh):
//   - No `writeIntervalMs` time-based throttle — only count events per
//     session between mandatory writes. Deployments that need an
//     interval trigger can layer their own timer.
//   - The flush barrier (`await ctx.sessions.flush(session)` in dsh) is
//     expressed here as `sessionPersistence.Checkpoint(id)`, run from
//     a worker goroutine so the scheduler lock is never blocked on IO.
//   - All cached reads are zero-I/O — the storage-domain's in-memory
//     tables serve every listing synchronously.
//   - Identity binding: the persisted record carries the session's
//     `createdAt` + `cwd` (the immutable log identity the cache rows
//     were folded from); reads reject records whose identity doesn't
//     match the caller's header.
package sessionprojectioncache

import (
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	storagedomain "go-harness/core/storage-domain"
)

// PluginName is the cordis plugin name (dsh: 'session-projection-cache').
const PluginName = "session-projection-cache"

// ServiceName is the cordis service key (dsh ctx.sessionProjectionCache).
const ServiceName = "sessionProjectionCache"

// EventTypeTurnEnd is the event type the cache treats as a mandatory
// write point (dsh turn/end). Sessions emit this string via
// sess.Append("turn/end", ...).
const EventTypeTurnEnd = "turn/end"

// Config is the cache's deployment config (dsh Config schema).
type Config struct {
	// WriteEveryEvents is the count throttle: every N committed events
	// per session force a durable checkpoint write between the three
	// mandatory points. Required; minimum 1.
	WriteEveryEvents int
}

// Service is the persisted projection cache. `Write` is the single
// barrier-gated write path; the public `CachedSnapshot` /
// `HydratePrepared` / `ColdSnapshot` are the zero-I/O read face.
type Service struct {
	ctx    *cordis.Context
	proj   *sessionproj.SessionProjectionRegistry
	store  *session.Store
	domain *storagedomain.Domain
	table  *storagedomain.Table

	mu       sync.Mutex
	dirty    map[string]int              // session id → pending events since last write
	known    map[string]*session.Session // session id → last seen live Session (survives store.Dispose)
	writerWG sync.WaitGroup              // tracks in-flight Write goroutines for Flush/Close
}

// CachedSnapshot is the zero-I/O listing read: whole values viewed
// straight from the in-memory tables (version-matching keys only), each
// cut carried with its watermark (lowest served-row seq). Returns nil
// when no usable row exists for the supplied lifecycle.
func (s *Service) CachedSnapshot(meta session.Header, keys []string) *sessionproj.ProjectionSnapshot {
	record := s.recordFor(meta)
	if record == nil {
		return nil
	}
	values := s.proj.ViewCheckpoint(record.rows, keys)
	if len(values) == 0 {
		return nil
	}
	// Block carries ONE cut: the lowest served watermark is the seq
	// every value is at least current as of.
	asOf := int64(-1)
	for _, row := range record.rows {
		if asOf == -1 || row.Seq < asOf {
			asOf = row.Seq
		}
	}
	return &sessionproj.ProjectionSnapshot{AsOfSeq: asOf, Values: values}
}

// HydratePrepared hydrates projection cells for an already-prepared
// Session without another persistence read. The cache seeds matching
// rows; the supplied exact log advances every unit to the observation
// cut. No checkpoint is written because the logical observation may
// contain recovery events not yet durable.
func (s *Service) HydratePrepared(sess *session.Session, meta session.Header, events []session.Event) (*sessionproj.ProjectionSnapshot, error) {
	record := s.recordFor(meta)
	var rows sessionproj.ProjectionCheckpoint
	if record != nil {
		rows = record.rows
	}
	snap, err := s.proj.Hydrate(sess, rows, events, 0)
	if err != nil {
		// Cached rows are disposable derived data. Retry from the
		// exact log so a stale schema cannot make a valid Session
		// unreadable.
		if record == nil {
			return nil, err
		}
		snap, err = s.proj.Hydrate(sess, sessionproj.ProjectionCheckpoint{}, events, 0)
		if err != nil {
			return nil, err
		}
	}
	return &snap, nil
}

// ColdSnapshot folds every registered unit from `Init` over `events`
// (the complete log, in seq order), seeding each from its identity-
// checked cached row when usable. The refreshed checkpoint is written
// back fire-and-forget; a failed write-back only costs a longer tail
// replay next time.
func (s *Service) ColdSnapshot(meta session.Header, events []session.Event) (*sessionproj.ProjectionSnapshot, error) {
	record := s.recordFor(meta)
	var rows sessionproj.ProjectionCheckpoint
	if record != nil {
		rows = record.rows
	}
	snap, refreshed, err := s.proj.Restore(rows, events, 0, meta)
	if err != nil {
		return nil, err
	}
	// Fire-and-forget refresh; failures keep the cache stale.
	id := meta.ID
	if err := s.writeRecord(id, meta, refreshed); err != nil {
		s.ctx.Logger().Warn("session-projection-cache: cold write-back failed (cache stays stale)",
			"session", id, "error", err.Error())
	}
	return &snap, nil
}

// Write durably checkpoints one live session NOW (mandatory points
// call this; tests may too). The registry cut is snapshotted at this
// boundary, the session's log is flushed to disk (`sessionPersistence.
// Checkpoint`) so the cache row never leads the log, then the cache
// record is replaced through the storage-domain write chain.
//
// Runs in a worker goroutine — every caller is on the scheduler lock.
// The goroutine is tracked on writerWG so Flush can wait for all
// in-flight writes (test cleanup / domain close both rely on it).
func (s *Service) Write(sess *session.Session) {
	s.writerWG.Add(1)
	go func() {
		defer s.writerWG.Done()
		if err := s.writeSync(sess); err != nil {
			s.ctx.Logger().Warn("session-projection-cache: write failed (cache stays stale)",
				"session", sess.ID(), "error", err.Error())
		}
	}()
}

// writeSync is the synchronous write path: checkpoint + flush barrier
// + table put. Returns the first error so callers can decide to log
// or escalate.
func (s *Service) writeSync(sess *session.Session) error {
	rows := s.proj.Checkpoint(sess)
	s.markClean(sess.ID())
	// Flush barrier: ensure the session's event log is durable on disk
	// before the cache row lands. Crash leaves the cache stale (longer
	// tail replay) but never ahead of the log (phantom values folded
	// from events no stored log contains).
	if st, ok := s.persistence(); ok {
		if err := st.Checkpoint(sess.ID()); err != nil {
			return fmt.Errorf("flush barrier: %w", err)
		}
	}
	return s.writeRecord(sess.ID(), sess.Header(), rows)
}

// writeRecord replaces one session's stored record with the supplied
// checkpoint rows + log identity.
func (s *Service) writeRecord(id string, header session.Header, rows sessionproj.ProjectionCheckpoint) error {
	identity := identityOf(header)
	// storage-domain's FieldObject validator only accepts the bare
	// map[string]any interface, not named map types. Re-shape rows +
	// identity into plain maps so the schema check passes.
	rowsOut := make(map[string]any, len(rows))
	for k, v := range rows {
		rowsOut[k] = map[string]any{
			"ver": v.Ver,
			"seq": v.Seq,
			"val": v.Val,
		}
	}
	record := map[string]any{
		FieldIdentity: identity,
		FieldRows:     rowsOut,
	}
	return s.table.Put(id, record)
}

// KnownSize returns the number of sessions currently pinned in the
// `known` map — these are sessions that have ever been live since the
// service booted, including ones already disposed. Diagnostic surface:
// the map survives Dispose by design (cache rows outlive live sessions),
// but it grows monotonically; a large `known` vs. `live` delta signals a
// retained-after-dispose leak candidate.
func (s *Service) KnownSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.known)
}

// TableRecordCount returns the number of records currently held in the
// underlying storage-domain table (the eager-loaded projection cache
// footprint). Diagnostic surface — host.runtimeStats reads this so an
// operator can size the in-memory projection cache without manually
// opening the storages/ JSON file.
func (s *Service) TableRecordCount() int {
	return s.domain.RecordCount(s.table.Name())
}

// Close shuts down the underlying storage-domain (drains the writer
// chain and releases the JSON file handle). Idempotent. Tests rely on
// this from t.Cleanup to avoid TempDir RemoveAll racing with the
// writer goroutine writing to disk after the test exits.
func (s *Service) Close() error {
	// Wait for in-flight Write goroutines to drain BEFORE closing
	// the underlying domain — otherwise a writer calling table.Put
	// after Close will hit ErrClosed (race-detector flagged).
	s.writerWG.Wait()
	if s.domain == nil {
		return nil
	}
	return s.domain.Close()
}

// Flush blocks until every in-flight Write goroutine has finished its
// table.Put. Tests use this when they need a deterministic barrier
// between Write + read instead of polling on snapshot state.
//
// Note: Flush only drains the cache.Write goroutines — the storage-
// domain writer chain (which processes enqueued Put fns) is a separate
// sink and is NOT drained here. For a full barrier that includes the
// chain, use Close (which closes writeCh and waits for runWriter to
// exit). The snapshot's ordering guarantees:
//
//   - cache.Write enqueues into the domain's writeCh (FIFO).
//   - runWriter processes the queue serially: data[key] = last record.
//   - Flush waits for cache.Write goroutines to finish their enqueue.
//   - CachedSnapshot reads data[key] AFTER Flush + a goroutine yield.
//     Multiple Writes fold the same final state (counter=10 in
//     TestConcurrentWritesAreSerialized) so the read is consistent.
//
// When the test fires 1 listener write + N concurrent test Writes
// (the creation-mandatory listener write is `counter=0`), the FIFO
// order depends on listener vs. test goroutine scheduling. If the
// listener write enqueues LAST, the read returns counter=0. To avoid
// this, tests should drain via Close (called from t.Cleanup) AFTER
// reading.
func (s *Service) Flush() {
	s.writerWG.Wait()
}

// estProjectionRowBytes is the rough Go-heap cost of one cached
// projection row (key + version + seq + value map). The 300 B figure
// absorbs projection-state variance (token-meter counters, todos list,
// goal driver state, etc.). Diagnostic surface only.
const estProjectionRowBytes = 300

// Bytes estimates the Go-heap footprint of the projection cache:
//
//  1. known map: Σ Session.Bytes() for every session it pins (the
//     events log of every ever-live session that hasn't been disposed
//     and forgotten yet — the leak signal).
//  2. table.data: rows × estProjectionRowBytes (already-folded
//     projection checkpoints loaded from the storage-domain JSON file).
//
// Live-session events are deliberately NOT double-counted (live sessions
// are pinned by Store.sessions, not known — known only retains sessions
// after dispose). The known count grows monotonically until the
// dispose-listener deletes the entry, so a known > live delta with no
// dispose traffic signals a leak.
func (s *Service) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sum int64
	for _, sess := range s.known {
		if sess != nil {
			sum += sess.Bytes()
		}
	}
	// Table footprint: sum across the table's records.
	sum += int64(s.domain.RecordCount(s.table.Name())) * estProjectionRowBytes
	return sum
}

// markClean resets one session's dirty bookkeeping.
func (s *Service) markClean(id string) {
	s.mu.Lock()
	delete(s.dirty, id)
	s.mu.Unlock()
}

// recordFor returns the stored record whose identity matches the
// supplied header, or nil (absent or unrelated lifecycle).
func (s *Service) recordFor(meta session.Header) *storedRecord {
	raw, ok := s.table.Get(meta.ID)
	if !ok {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	id, ok := m[FieldIdentity].(map[string]any)
	if !ok {
		return nil
	}
	rows, ok := m[FieldRows].(map[string]any)
	if !ok {
		return nil
	}
	want := identityOf(meta)
	if !identityMatches(id, want) {
		return nil
	}
	parsed := parseRows(rows)
	return &storedRecord{identity: id, rows: parsed}
}

// persistence fetches the optional session-persistence service. The
// cache still works without it (no flush barrier — degraded but
// functional); this matches dsh's behavior where persistence is a
// sibling concern.
func (s *Service) persistence() (sessionPersistenceStore, bool) {
	v, ok := s.ctx.Get("sessionPersistence")
	if !ok {
		return nil, false
	}
	st, ok := v.(sessionPersistenceStore)
	return st, ok
}

// sessionPersistenceStore is the narrow handle the cache needs
// (avoid importing core/session-persistence here for plugin-isolation
// reasons; the actual type satisfies this interface's shape).
type sessionPersistenceStore interface {
	Checkpoint(id string) error
}

// identityOf projects a header onto the identity fields a record is
// bound to.
func identityOf(header session.Header) map[string]any {
	id := map[string]any{"createdAt": header.CreatedAt}
	if header.Cwd != "" {
		id["cwd"] = header.Cwd
	}
	return id
}

// identityMatches compares a stored identity block to the expected one.
func identityMatches(stored, expected map[string]any) bool {
	if stored["createdAt"] != expected["createdAt"] {
		return false
	}
	if stored["cwd"] != expected["cwd"] {
		return false
	}
	return true
}

// storedRecord is the in-memory view of one cached session's row.
type storedRecord struct {
	identity map[string]any
	rows     sessionproj.ProjectionCheckpoint
}

// parseRows converts a `map[string]any` (from storage-domain) to a
// typed ProjectionCheckpoint. Malformed rows are dropped silently —
// they're stale or foreign; the registry's ver check at read time
// catches them too.
func parseRows(raw map[string]any) sessionproj.ProjectionCheckpoint {
	out := sessionproj.ProjectionCheckpoint{}
	for key, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		ver, _ := m["ver"].(int)
		seq := int64(-1)
		switch s := m["seq"].(type) {
		case int:
			seq = int64(s)
		case int64:
			seq = s
		case float64:
			seq = int64(s)
		}
		out[key] = sessionproj.ProjectionCheckpointRow{Ver: ver, Seq: seq, Val: m["val"]}
	}
	return out
}
