// Cursor encode/decode + stale-generation detection. Cursors are
// base64url(JSON({version, instance, scope, fingerprint, generation,
// offset})) — opaque to callers; the engine rejects cursors whose
// instance, scope, fingerprint, or generation does not match the
// current request (dsh SessionSearchCursor parity).
//
// Cursor formats are NOT shared across processes: each harness instance
// carries its own UUID so a resumed harness rejects cursors produced
// before the restart (the post-restart generation has advanced).

package sessionquerysqlite

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// cursorPayloadV1 is the wire shape stored inside every encoded cursor.
// Adding fields is allowed; renaming or removing is a wire break.
type cursorPayloadV1 struct {
	Version     int    `json:"version"`
	Instance    string `json:"instance"`
	Scope       string `json:"scope"` // "sessions" | "events"
	Fingerprint string `json:"fingerprint"`
	Generation  string `json:"generation"` // "main:<n>" | "live:<n>" | "persisted:<epoch>:<n>"
	Offset      int    `json:"offset"`
}

const cursorVersion = 1

// encodeCursor serializes a cursor payload to the opaque wire form.
// Callers pre-fill every field; this function does no validation.
func encodeCursor(p cursorPayloadV1) string {
	raw, err := json.Marshal(p)
	if err != nil {
		// JSON marshal of a struct with string/int fields cannot fail
		// in practice — guard defensively but never panic.
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeCursor validates an opaque cursor against the current request
// fingerprint + generation. Returns the offset (rows already consumed)
// on success. Failures map to SESSION_QUERY_INVALID_CURSOR or
// SESSION_QUERY_STALE_CURSOR; both are returned as *SessionQueryError so
// the service-boundary layer can translate them cleanly.
func decodeCursor(cursor, instance, scope, fingerprint, generation string) (int, error) {
	if cursor == "" {
		return 0, invalidCursor(fmt.Errorf("cursor is empty"))
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, invalidCursor(err)
	}
	var p cursorPayloadV1
	if err := json.Unmarshal(raw, &p); err != nil {
		return 0, invalidCursor(err)
	}
	if p.Version != cursorVersion {
		return 0, invalidCursor(fmt.Errorf("cursor version %d, expected %d", p.Version, cursorVersion))
	}
	if p.Instance != instance {
		return 0, invalidCursor(fmt.Errorf("cursor instance mismatch"))
	}
	if p.Scope != scope {
		return 0, invalidCursor(fmt.Errorf("cursor scope %q does not match request scope %q", p.Scope, scope))
	}
	if p.Fingerprint != fingerprint {
		return 0, invalidCursor(fmt.Errorf("cursor fingerprint does not match the current request"))
	}
	if p.Generation != generation {
		return 0, &SessionQueryError{
			Code:    CodeStaleCursor,
			Message: "session-search cursor is stale because its relevant corpus changed",
		}
	}
	if p.Offset < 0 {
		return 0, invalidCursor(fmt.Errorf("cursor offset is negative"))
	}
	return p.Offset, nil
}

// invalidCursor returns the canonical "invalid cursor" error.
func invalidCursor(cause error) *SessionQueryError {
	return &SessionQueryError{
		Code:    CodeInvalidCursor,
		Message: "session-search cursor is invalid",
		Cause:   cause,
	}
}

// requestFingerprint builds a deterministic JSON identity for a
// normalized request. Two requests with the same identity share cursor
// generation (dsh requestFingerprint).
func requestFingerprintSession(req NormalizedSessionRequest) string {
	type fp struct {
		Scope          string                     `json:"scope"`
		Query          string                     `json:"query"`
		SessionFilters []SessionResultFilter      `json:"sessionFilters"`
		EventFilters   []SessionEventResultFilter `json:"eventFilters"`
		Limit          int                        `json:"limit"`
	}
	raw, _ := json.Marshal(fp{
		Scope:          "sessions",
		Query:          req.Query,
		SessionFilters: req.SessionFilters,
		EventFilters:   req.EventFilters,
		Limit:          req.Limit,
	})
	return string(raw)
}

// requestFingerprintEvent builds the within-session fingerprint.
func requestFingerprintEvent(req NormalizedEventRequest) string {
	type fp struct {
		Scope     string                     `json:"scope"`
		SessionID string                     `json:"sessionId"`
		Query     string                     `json:"query"`
		Filters   []SessionEventResultFilter `json:"filters"`
		Limit     int                        `json:"limit"`
	}
	raw, _ := json.Marshal(fp{
		Scope:     "events",
		SessionID: req.SessionID,
		Query:     req.Query,
		Filters:   req.Filters,
		Limit:     req.Limit,
	})
	return string(raw)
}
