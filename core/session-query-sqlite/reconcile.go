// Reconciliation: diff the corpus (live + persisted) against the
// indexed state and apply deltas in a single SQLite transaction.
//
// The reconciliation loop is the heart of corpus sync — it observes
// one consistent snapshot of the live + persisted sessions, compares
// per-session revisions/fingerprints with what's in the FTS tables,
// and writes only the changes. dsh _reconcile() parity.
//
// It runs only on demand — before each search (dsh pulls the same way;
// there are no event listeners). The persisted side reads
// *persistence.Store directly: Snapshots() lists id + file revision
// (size + mtime) without opening any log, and only sessions whose
// revision differs from the indexed one are cold-loaded. Live sessions
// are fingerprinted from memory.

package sessionquerysqlite

import (
	"context"
	"database/sql"

	"go-harness/core/session"
	"go-harness/core/session-persistence"
)

// reconcile runs the corpus-sync state machine. Caller must hold the
// serialized gate.
func (e *Engine) reconcile(ctx context.Context, db *sql.DB) (persistenceBinding, error) {
	e.genMu.Lock()
	persistence := e.persistence
	lastID := e.lastPersistenceID
	hasLast := e.hasLastPersistence
	globalGen := e.globalGeneration
	e.genMu.Unlock()

	persistedRows, err := e.indexedPersistedRows(db)
	if err != nil {
		return persistenceBinding{}, err
	}
	liveRows, err := e.indexedLiveRows(db)
	if err != nil {
		return persistenceBinding{}, err
	}
	indexedPersisted := make(map[string]IndexedPersistedRow, len(persistedRows))
	for _, r := range persistedRows {
		indexedPersisted[r.ID] = r
	}
	indexedLive := make(map[string]IndexedLiveRow, len(liveRows))
	for _, r := range liveRows {
		indexedLive[r.ID] = r
	}

	// Indexed revisions are only comparable against the same persistence
	// instance (dsh canReuseIndexed).
	canReuseIndexed := !hasLast || lastID == persistencePointer(persistence)
	observation, err := e.observeStable(ctx, persistence, indexedPersisted, canReuseIndexed)
	if err != nil {
		return persistenceBinding{}, err
	}

	// Compute the writes. Only entries the observation actually loaded
	// (revision differs from the index, no live owner) are rewritten.
	// Persistence deletes only fire when the observation came from a
	// persistence-backed snapshot (avoid wiping the persisted index
	// when ctx.sessions is empty AND no persistence is mounted).
	var persistentChanges []persistedChange
	var persistentDeletes []string
	for _, p := range observation.persisted {
		if p.loaded {
			persistentChanges = append(persistentChanges, p)
		}
	}
	if observation.persistenceBound {
		for id := range indexedPersisted {
			if _, ok := observation.persisted[id]; !ok {
				persistentDeletes = append(persistentDeletes, id)
			}
		}
	}

	// Live changes: fingerprint-based diff.
	var liveChanges []liveChange
	var liveDeletes []string
	for _, l := range observation.live {
		cur, ok := indexedLive[l.header.ID]
		_, wantPersisted := observation.persisted[l.header.ID]
		if !ok || cur.Fingerprint != l.fingerprint || cur.Persisted != wantPersisted {
			liveChanges = append(liveChanges, l)
		}
	}
	// Live deletes only when ctx.sessions is mounted; otherwise the
	// empty observation doesn't prove rows should be removed.
	if e.ctx != nil {
		_, hasSessionsStore := e.ctx.Get("sessions")
		if hasSessionsStore {
			for id := range indexedLive {
				if _, ok := observation.live[id]; !ok {
					liveDeletes = append(liveDeletes, id)
				}
			}
		}
	}

	pointerChanged := hasLast && lastID != uintptr(0) && observation.persistenceID != lastID
	hasWrites := len(persistentChanges) > 0 || len(persistentDeletes) > 0 ||
		len(liveChanges) > 0 || len(liveDeletes) > 0

	e.genMu.Lock()
	newMain := globalGen
	newLocal := e.localGeneration
	if len(persistentChanges) > 0 || len(persistentDeletes) > 0 {
		newMain++
	}
	type liveReplacement struct {
		entry     liveChange
		gen       int64
		persisted bool
	}
	var liveReplacements []liveReplacement
	for _, l := range liveChanges {
		base := newMain
		if base < newLocal {
			base = newLocal
		}
		newLocal = base + 1
		_, persisted := observation.persisted[l.header.ID]
		liveReplacements = append(liveReplacements, liveReplacement{
			entry:     l,
			gen:       newLocal,
			persisted: persisted,
		})
	}
	e.genMu.Unlock()

	if hasWrites {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return persistenceBinding{}, &SessionQueryError{
				Code:    CodeIndexFailed,
				Message: "session-search reconciliation: begin tx",
				Cause:   err,
			}
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		for _, id := range persistentDeletes {
			if _, err := tx.Exec("DELETE FROM persisted_docs WHERE session_id = ?", id); err != nil {
				return persistenceBinding{}, &SessionQueryError{
					Code:    CodeIndexFailed,
					Message: "session-search reconciliation: delete persisted_docs",
					Cause:   err,
				}
			}
			if _, err := tx.Exec("DELETE FROM persisted_sessions WHERE id = ?", id); err != nil {
				return persistenceBinding{}, &SessionQueryError{
					Code:    CodeIndexFailed,
					Message: "session-search reconciliation: delete persisted_sessions",
					Cause:   err,
				}
			}
		}
		for _, p := range persistentChanges {
			if err := e.replacePersistedSessionTx(ctx, tx, p, newMain); err != nil {
				return persistenceBinding{}, err
			}
		}
		if len(persistentChanges) > 0 || len(persistentDeletes) > 0 {
			if _, err := tx.Exec("UPDATE search_state SET global_generation = ? WHERE singleton = 1", newMain); err != nil {
				return persistenceBinding{}, &SessionQueryError{
					Code:    CodeIndexFailed,
					Message: "session-search reconciliation: update global_generation",
					Cause:   err,
				}
			}
		}
		for _, id := range liveDeletes {
			if _, err := tx.Exec("DELETE FROM temp.live_docs WHERE session_id = ?", id); err != nil {
				return persistenceBinding{}, &SessionQueryError{
					Code:    CodeIndexFailed,
					Message: "session-search reconciliation: delete live_docs",
					Cause:   err,
				}
			}
			if _, err := tx.Exec("DELETE FROM temp.live_sessions WHERE id = ?", id); err != nil {
				return persistenceBinding{}, &SessionQueryError{
					Code:    CodeIndexFailed,
					Message: "session-search reconciliation: delete live_sessions",
					Cause:   err,
				}
			}
		}
		for _, r := range liveReplacements {
			if err := e.replaceLiveSessionTx(ctx, tx, r.entry, r.gen, r.persisted); err != nil {
				return persistenceBinding{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return persistenceBinding{}, &SessionQueryError{
				Code:    CodeIndexFailed,
				Message: "session-search reconciliation: commit",
				Cause:   err,
			}
		}
		committed = true
	}

	e.genMu.Lock()
	if hasWrites || pointerChanged {
		e.globalGeneration++
	}
	if pointerChanged {
		e.persistenceEpoch++
	}
	e.localGeneration = newLocal
	e.lastPersistenceID = observation.persistenceID
	e.hasLastPersistence = true
	e.hasObservedOnce = true
	persistenceID := observation.persistenceID
	persistenceBound := observation.persistenceBound
	e.genMu.Unlock()

	return persistenceBinding{
		persistenceID:    persistenceID,
		persistenceBound: persistenceBound,
	}, nil
}

// observeStable reads the corpus and verifies it stayed put across the
// read (dsh _observeStable, STABLE_OBSERVATION_ATTEMPTS = 2).
//
// The persisted side lists id + revision from one directory read
// (persistence.Snapshots) and cold-loads only sessions whose revision
// differs from the indexed one and that have no live owner — an idle
// corpus costs one ReadDir, not a decompress + parse of every log.
type stableObservation struct {
	persisted        map[string]persistedChange
	live             map[string]liveChange
	persistenceID    uintptr
	persistenceBound bool
}

func (e *Engine) observeStable(ctx context.Context, persistence *persistence.Store, indexed map[string]IndexedPersistedRow, canReuseIndexed bool) (stableObservation, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return stableObservation{}, abortedError(err)
		}
		initiallyLive := e.liveSessionIDs()
		var persistenceID uintptr
		persistenceBound := false
		var persistedSnapshots map[string]persistedChange
		if persistence != nil {
			persistenceBound = true
			persistenceID = persistencePointer(persistence)
			before, err := persistence.Snapshots()
			if err != nil {
				return stableObservation{}, &SessionQueryError{
					Code:    CodePersistenceFailed,
					Message: "session-search persistence list failed",
					Cause:   err,
				}
			}
			persistedSnapshots = make(map[string]persistedChange, len(before))
			for _, snap := range before {
				entry := persistedChange{header: session.Header{ID: snap.ID}, revision: snap.Revision}
				persistedSnapshots[snap.ID] = entry
				if canReuseIndexed {
					if row, ok := indexed[snap.ID]; ok && row.Revision == snap.Revision {
						continue
					}
				}
				// A live owner's log is indexed from memory (live side);
				// the persisted row catches up once the owner is gone.
				if _, live := initiallyLive[snap.ID]; live {
					continue
				}
				if err := ctx.Err(); err != nil {
					return stableObservation{}, abortedError(err)
				}
				sess, err := persistence.LoadCached(snap.ID)
				if err != nil {
					return stableObservation{}, &SessionQueryError{
						Code:    CodePersistenceFailed,
						Message: "session-search: cold log read failed",
						Cause:   err,
					}
				}
				if sess == nil {
					continue
				}
				header := sess.Header()
				entry.header = header
				entry.documents = extractDocuments(header, sess.Events())
				entry.loaded = true
				persistedSnapshots[snap.ID] = entry
			}
			after, err := persistence.Snapshots()
			if err != nil {
				return stableObservation{}, &SessionQueryError{
					Code:    CodePersistenceFailed,
					Message: "session-search: persistence re-list failed",
					Cause:   err,
				}
			}
			if !samePersistenceSnapshots(after, persistedSnapshots) {
				continue
			}
		}
		liveSnapshots := e.observeLive(ctx)
		if !sameSessionIDs(initiallyLive, liveSnapshots) {
			continue
		}
		return stableObservation{
			persisted:        persistedSnapshots,
			live:             liveSnapshots,
			persistenceID:    persistenceID,
			persistenceBound: persistenceBound,
		}, nil
	}
	return stableObservation{}, &SessionQueryError{
		Code:    CodePersistenceFailed,
		Message: "session-search persistence observation did not stabilize after one retry",
	}
}

func abortedError(err error) error {
	return &SessionQueryError{
		Code:    CodeAborted,
		Message: "session-search aborted",
		Cause:   err,
	}
}

// liveSessionIDs lists the in-memory session ids (the live owners).
func (e *Engine) liveSessionIDs() map[string]struct{} {
	out := map[string]struct{}{}
	for _, sess := range e.liveSessions() {
		out[sess.ID()] = struct{}{}
	}
	return out
}

// liveSessions returns the in-memory sessions (nil when ctx.sessions is
// not mounted).
func (e *Engine) liveSessions() []*session.Session {
	if e.ctx == nil {
		return nil
	}
	raw, _ := e.ctx.Get("sessions")
	if raw == nil {
		return nil
	}
	var out []*session.Session
	for _, sess := range sessionListFromStore(raw) {
		if sess != nil {
			out = append(out, sess)
		}
	}
	return out
}

// observeLive builds the live snapshot from the in-memory session
// store.
func (e *Engine) observeLive(ctx context.Context) map[string]liveChange {
	sessions := e.liveSessions()
	out := make(map[string]liveChange, len(sessions))
	for _, sess := range sessions {
		if err := ctx.Err(); err != nil {
			return out
		}
		events := sess.Events()
		header := sess.Header()
		out[header.ID] = liveChange{
			header:      header,
			fingerprint: computeFingerprint(header, len(events), events),
			documents:   extractDocuments(header, events),
		}
	}
	return out
}

// sessionListFromStore adapts the cordis service extraction. Defensive
// nil checks throughout.
func sessionListFromStore(raw any) []*session.Session {
	type lister interface {
		List() []*session.Session
	}
	if l, ok := raw.(lister); ok {
		return l.List()
	}
	return nil
}

// persistedChange is one persisted session's observation. loaded marks
// entries whose log was cold-read this round (revision changed): only
// those carry header + documents and are rewritten in the index.
type persistedChange struct {
	header    session.Header
	revision  string
	documents []SessionEventSearchDocument
	loaded    bool
}

// liveChange is the live observation for one session.
type liveChange struct {
	header      session.Header
	fingerprint string
	documents   []SessionEventSearchDocument
}

// samePersistenceSnapshots checks that the second listing produced the
// same id → revision set as the first (stability: no log was written
// while the observation read the corpus).
func samePersistenceSnapshots(second []persistence.Snapshot, first map[string]persistedChange) bool {
	if len(second) != len(first) {
		return false
	}
	for _, snap := range second {
		if p, ok := first[snap.ID]; !ok || p.revision != snap.Revision {
			return false
		}
	}
	return true
}

// sameSessionIDs checks that live membership did not change while the
// observation ran (dsh sameSessionIds).
func sameSessionIDs(first map[string]struct{}, second map[string]liveChange) bool {
	if len(first) != len(second) {
		return false
	}
	for id := range second {
		if _, ok := first[id]; !ok {
			return false
		}
	}
	return true
}

// indexedPersistedRows reads the current persisted_sessions rows.
func (e *Engine) indexedPersistedRows(db *sql.DB) ([]IndexedPersistedRow, error) {
	rows, err := db.Query("SELECT id, revision, generation FROM persisted_sessions")
	if err != nil {
		return nil, &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: read indexed persisted_sessions",
			Cause:   err,
		}
	}
	defer func() { _ = rows.Close() }()
	var out []IndexedPersistedRow
	for rows.Next() {
		var r IndexedPersistedRow
		if err := rows.Scan(&r.ID, &r.Revision, &r.Generation); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// indexedLiveRows reads the current temp.live_sessions rows.
func (e *Engine) indexedLiveRows(db *sql.DB) ([]IndexedLiveRow, error) {
	rows, err := db.Query("SELECT id, fingerprint, persisted, generation FROM temp.live_sessions")
	if err != nil {
		return nil, &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: read indexed live_sessions",
			Cause:   err,
		}
	}
	defer func() { _ = rows.Close() }()
	var out []IndexedLiveRow
	for rows.Next() {
		var r IndexedLiveRow
		if err := rows.Scan(&r.ID, &r.Fingerprint, &r.Persisted, &r.Generation); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// replacePersistedSessionTx writes one session's persistent rows in
// the transaction.
func (e *Engine) replacePersistedSessionTx(ctx context.Context, tx *sql.Tx, p persistedChange, generation int64) error {
	if err := ctx.Err(); err != nil {
		return &SessionQueryError{Code: CodeAborted, Message: "session-search aborted", Cause: err}
	}
	if _, err := tx.Exec("DELETE FROM persisted_docs WHERE session_id = ?", p.header.ID); err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: replace persisted DELETE docs",
			Cause:   err,
		}
	}
	if _, err := tx.Exec("DELETE FROM persisted_sessions WHERE id = ?", p.header.ID); err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: replace persisted DELETE session",
			Cause:   err,
		}
	}
	header := headerBindings(p.header)
	if _, err := tx.Exec(`
		INSERT INTO persisted_sessions
			(id, version, created_at, cwd, parent_session, seed_length, delegation_depth, agent_preset, revision, generation)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		header[0], header[1], header[2], header[3], header[4], header[5], header[6], header[7],
		p.revision, generation,
	); err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: replace persisted INSERT session",
			Cause:   err,
		}
	}
	docInsert, err := tx.Prepare(`
		INSERT INTO persisted_docs (text, session_id, seq, type, time, surface, codepoint_length)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: prepare doc insert",
			Cause:   err,
		}
	}
	defer func() { _ = docInsert.Close() }()
	for _, d := range p.documents {
		text := sanitizeFTSText(d.Text)
		codepointLen := int64(runeCount(text))
		if _, err := docInsert.Exec(text, d.SessionID, d.Seq, d.Type, d.Time, d.Surface, codepointLen); err != nil {
			return &SessionQueryError{
				Code:    CodeIndexFailed,
				Message: "session-search: insert doc",
				Cause:   err,
			}
		}
	}
	return nil
}

// replaceLiveSessionTx writes one session's live (TEMP) rows.
func (e *Engine) replaceLiveSessionTx(ctx context.Context, tx *sql.Tx, l liveChange, generation int64, persisted bool) error {
	if err := ctx.Err(); err != nil {
		return &SessionQueryError{Code: CodeAborted, Message: "session-search aborted", Cause: err}
	}
	if _, err := tx.Exec("DELETE FROM temp.live_docs WHERE session_id = ?", l.header.ID); err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: replace live DELETE docs",
			Cause:   err,
		}
	}
	if _, err := tx.Exec("DELETE FROM temp.live_sessions WHERE id = ?", l.header.ID); err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: replace live DELETE session",
			Cause:   err,
		}
	}
	header := headerBindings(l.header)
	persistedFlag := int64(0)
	if persisted {
		persistedFlag = 1
	}
	if _, err := tx.Exec(`
		INSERT INTO temp.live_sessions
			(id, version, created_at, cwd, parent_session, seed_length, delegation_depth, agent_preset, fingerprint, persisted, generation)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		header[0], header[1], header[2], header[3], header[4], header[5], header[6], header[7],
		l.fingerprint, persistedFlag, generation,
	); err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: replace live INSERT session",
			Cause:   err,
		}
	}
	docInsert, err := tx.Prepare(`
		INSERT INTO temp.live_docs (text, session_id, seq, type, time, surface, codepoint_length)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: prepare live doc insert",
			Cause:   err,
		}
	}
	defer func() { _ = docInsert.Close() }()
	for _, d := range l.documents {
		text := sanitizeFTSText(d.Text)
		codepointLen := int64(runeCount(text))
		if _, err := docInsert.Exec(text, d.SessionID, d.Seq, d.Type, d.Time, d.Surface, codepointLen); err != nil {
			return &SessionQueryError{
				Code:    CodeIndexFailed,
				Message: "session-search: insert live doc",
				Cause:   err,
			}
		}
	}
	return nil
}

// persistenceBinding carries the resolved pointer for the current
// reconcile so the cursor generation can include a pointer epoch.
type persistenceBinding struct {
	persistenceID    uintptr
	persistenceBound bool
}

// headerBindings turns a session.Header into the column-bound slice
// persisted_sessions / temp.live_sessions INSERTs take.
func headerBindings(h session.Header) []any {
	var cwd, parent, preset any
	if h.Cwd != "" {
		cwd = h.Cwd
	}
	if h.ParentSession != "" {
		parent = h.ParentSession
	}
	if h.AgentPreset != "" {
		preset = h.AgentPreset
	}
	var seedLen any
	if h.SeedLength > 0 {
		seedLen = h.SeedLength
	}
	var depth any
	if h.DelegationDepth > 0 {
		depth = h.DelegationDepth
	}
	return []any{h.ID, h.Version, h.CreatedAt, cwd, parent, seedLen, depth, preset}
}

// runeCount is a tiny helper for code-point counting.
func runeCount(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}
