// Public API: SearchSessions and SearchEvents. These are the methods
// tool-session-query and the (future) session.search RPC stub consume.
//
// Each call goes through the serialized gate, then opens the database
// (lazily for openAt:"first-search"), then reconciles (cheap when
// nothing changed), then runs the appropriate query and returns the
// page + cursor.

package sessionquerysqlite

import (
	"context"
	"database/sql"
	"fmt"
)

// SearchSessions runs a cross-session full-text query and returns the
// first page.
func (e *Engine) SearchSessions(ctx context.Context, req SessionSearchRequest) (SessionSearchPage, error) {
	if err := e.assertSearchEnabled(); err != nil {
		return SessionSearchPage{}, err
	}
	normalized, err := normalizeSessionRequest(req, QueryLimits{
		DefaultLimit: e.cfg.DefaultLimit,
		MaxLimit:     e.cfg.MaxLimit,
	})
	if err != nil {
		return SessionSearchPage{}, err
	}
	var out SessionSearchPage
	err = e.serialized(func() error {
		db, err := e.openOrClosed()
		if err != nil {
			return err
		}
		binding, err := e.reconcile(ctx, db)
		if err != nil {
			return err
		}
		offset := 0
		if normalized.Cursor != "" {
			fp := requestFingerprintSession(normalized)
			offset, err = decodeCursor(normalized.Cursor, e.instID, "sessions", fp, generationLabelFor(binding))
			if err != nil {
				return err
			}
		}
		rows, err := e.querySessions(db, normalized, binding.persistenceBound, offset)
		if err != nil {
			return err
		}
		out.Items = make([]SessionSearchHit, 0, len(rows))
		hasMore := len(rows) > normalized.Limit
		if hasMore {
			rows = rows[:normalized.Limit]
		}
		for _, r := range rows {
			out.Items = append(out.Items, e.rowToSessionHit(r))
		}
		if hasMore {
			fp := requestFingerprintSession(normalized)
			out.NextCursor = encodeCursor(cursorPayloadV1{
				Version:     1,
				Instance:    e.instID,
				Scope:       "sessions",
				Fingerprint: fp,
				Generation:  generationLabelFor(binding),
				Offset:      offset + normalized.Limit,
			})
		}
		return nil
	})
	return out, err
}

// SearchEvents runs a within-session full-text query.
func (e *Engine) SearchEvents(ctx context.Context, req SessionEventSearchRequest) (SessionEventSearchPage, error) {
	if err := e.assertSearchEnabled(); err != nil {
		return SessionEventSearchPage{}, err
	}
	normalized, err := normalizeEventRequest(req, QueryLimits{
		DefaultLimit: e.cfg.DefaultLimit,
		MaxLimit:     e.cfg.MaxLimit,
	})
	if err != nil {
		return SessionEventSearchPage{}, err
	}
	var out SessionEventSearchPage
	err = e.serialized(func() error {
		db, err := e.openOrClosed()
		if err != nil {
			return err
		}
		binding, err := e.reconcile(ctx, db)
		if err != nil {
			return err
		}
		header, err := e.lookupSessionHeader(db, normalized.SessionID, binding)
		if err != nil {
			return err
		}
		offset := 0
		if normalized.Cursor != "" {
			fp := requestFingerprintEvent(normalized)
			offset, err = decodeCursor(normalized.Cursor, e.instID, "events", fp, generationLabelFor(binding))
			if err != nil {
				return err
			}
		}
		rows, err := e.queryEvents(db, normalized, binding.persistenceBound, offset)
		if err != nil {
			return err
		}
		out.Session = header
		out.Items = make([]SessionEventSearchHit, 0, len(rows))
		hasMore := len(rows) > normalized.Limit
		if hasMore {
			rows = rows[:normalized.Limit]
		}
		for _, r := range rows {
			out.Items = append(out.Items, e.rowToEventHit(r))
		}
		if hasMore {
			fp := requestFingerprintEvent(normalized)
			out.NextCursor = encodeCursor(cursorPayloadV1{
				Version:     1,
				Instance:    e.instID,
				Scope:       "events",
				Fingerprint: fp,
				Generation:  generationLabelFor(binding),
				Offset:      offset + normalized.Limit,
			})
		}
		return nil
	})
	return out, err
}

// lookupSessionHeader resolves the target session's header from the
// indexed state (live preferred).
func (e *Engine) lookupSessionHeader(db *sql.DB, sessionID string, binding persistenceBinding) (SessionHeader, error) {
	row := db.QueryRow(`
		SELECT id, version, created_at, cwd, parent_session, seed_length, delegation_depth, agent_preset
		FROM temp.live_sessions
		WHERE id = ?`, sessionID)
	h, err := scanSessionHeaderRow(row)
	if err == nil {
		return h, nil
	}
	if binding.persistenceBound {
		row = db.QueryRow(`
			SELECT id, version, created_at, cwd, parent_session, seed_length, delegation_depth, agent_preset
			FROM persisted_sessions
			WHERE id = ?`, sessionID)
		h, err = scanSessionHeaderRow(row)
		if err == nil {
			return h, nil
		}
	}
	return SessionHeader{}, &SessionQueryError{
		Code:    CodeSessionNotFound,
		Message: fmt.Sprintf("session %q not found", sessionID),
	}
}

// scanSessionHeaderRow turns one persisted_sessions / live_sessions
// row into a SessionHeader.
func scanSessionHeaderRow(row interface {
	Scan(dest ...any) error
}) (SessionHeader, error) {
	var h SessionHeader
	var cwd, p, preset sql.NullString
	var seedLen, depth sql.NullInt64
	if err := row.Scan(&h.ID, &h.Version, &h.CreatedAt, &cwd, &p, &seedLen, &depth, &preset); err != nil {
		return SessionHeader{}, err
	}
	if cwd.Valid {
		h.Cwd = cwd.String
	}
	if p.Valid {
		h.ParentSession = p.String
	}
	if preset.Valid {
		h.AgentPreset = preset.String
	}
	if seedLen.Valid {
		h.SeedLength = int(seedLen.Int64)
	}
	if depth.Valid {
		h.DelegationDepth = int(depth.Int64)
	}
	return h, nil
}

// generationLabelFor returns the canonical cursor generation label
// for the current binding.
func generationLabelFor(b persistenceBinding) string {
	if b.persistenceBound {
		return fmt.Sprintf("main:%d:%t", b.persistenceID, b.persistenceBound)
	}
	return "main:0:false"
}
