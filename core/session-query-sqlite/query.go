// SQL query construction + execution. Two main entry points:
//
//   - querySessions(req): CTE that joins persisted_docs and live_docs,
//     filters, partitions by session_id taking row 1, and returns the
//     strongest hit per session.
//   - queryEvents(req): within-session FTS5 search returning all
//     matches.
//
// Snippet creation delegates to makeSnippet() (dsh parity:
// normalizeMarkedText + Unicode-code-point-aware window).
//
// Filter compilation lives in query_filters.go (split for testability).

package sessionquerysqlite

import (
	"database/sql"
	"fmt"
	"strings"
)

// searchRow is one row from the unified selectedDocumentsSql CTE.
// Columns mirror the persisted_sessions + persisted_docs / live_*
// schema.
type searchRow struct {
	sessionID       string
	version         int64
	createdAt       int64
	cwd             sql.NullString
	parentSession   sql.NullString
	seedLength      sql.NullInt64
	delegationDepth sql.NullInt64
	agentPreset     sql.NullString
	live            int64
	persisted       int64
	seq             int64
	typ             string
	time            int64
	surface         string
	markedText      string
	matchCount      int64
	documentLength  int64
}

// querySessions runs the cross-session FTS5 query and returns ranked
// rows. Caller must hold the serialized gate.
func (e *Engine) querySessions(db *sql.DB, req NormalizedSessionRequest, persistenceBound bool, offset int) ([]searchRow, error) {
	where, params, err := buildSessionWhere(req.SessionFilters, req.EventFilters)
	if err != nil {
		return nil, err
	}
	bindingCount := selectedDocumentsParamCount + len(params) + 2
	if err := assertPortableBindingCount(bindingCount); err != nil {
		return nil, err
	}

	allParams := make([]any, 0, bindingCount)
	allParams = append(allParams, selectedDocumentsParamValues(req.Query, persistenceBound)...)
	allParams = append(allParams, params...)
	allParams = append(allParams, req.Limit+1, offset)

	sqlText := selectedDocumentsSQL + `
		),
		filtered AS (
			SELECT * FROM matched
			` + renderWhereClause(where) + `
		),
		ranked AS (
			SELECT *, ROW_NUMBER() OVER (
				PARTITION BY session_id
				ORDER BY match_count DESC, document_length ASC, time DESC, seq DESC
			) AS event_rank
			FROM filtered
		)
		SELECT
			session_id, version, created_at, cwd, parent_session,
			seed_length, delegation_depth, agent_preset, live, persisted,
			seq, type, time, surface, marked_text, document_length, match_count
		FROM ranked
		WHERE event_rank = 1
		ORDER BY match_count DESC, document_length ASC, time DESC, session_id ASC, seq DESC
		LIMIT ? OFFSET ?`

	rows, err := db.Query(sqlText, allParams...)
	if err != nil {
		return nil, &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: querySessions failed",
			Cause:   err,
		}
	}
	defer func() { _ = rows.Close() }()
	return scanSearchRows(rows)
}

// queryEvents runs the within-session FTS5 query and returns ranked
// rows. Caller must hold the serialized gate.
func (e *Engine) queryEvents(db *sql.DB, req NormalizedEventRequest, persistenceBound bool, offset int) ([]searchRow, error) {
	where, params, err := buildEventWhere(req.Filters)
	if err != nil {
		return nil, err
	}
	bindingCount := selectedDocumentsParamCount + len(params) + 2
	if err := assertPortableBindingCount(bindingCount); err != nil {
		return nil, err
	}
	allParams := make([]any, 0, bindingCount)
	allParams = append(allParams, selectedDocumentsParamValues(req.Query, persistenceBound)...)
	allParams = append(allParams, req.SessionID)
	allParams = append(allParams, params...)
	allParams = append(allParams, req.Limit+1, offset)

	sqlText := selectedDocumentsSQL + `
		SELECT * FROM matched
		WHERE session_id = ? ` + renderAnd(where) + `
		ORDER BY match_count DESC, document_length ASC, time DESC, seq DESC
		LIMIT ? OFFSET ?`

	rows, err := db.Query(sqlText, allParams...)
	if err != nil {
		return nil, &SessionQueryError{
			Code:    CodeIndexFailed,
			Message: "session-search: queryEvents failed",
			Cause:   err,
		}
	}
	defer func() { _ = rows.Close() }()
	return scanSearchRows(rows)
}

// scanSearchRows materializes one searchRow per result.
func scanSearchRows(rows *sql.Rows) ([]searchRow, error) {
	var out []searchRow
	for rows.Next() {
		var r searchRow
		if err := rows.Scan(
			&r.sessionID, &r.version, &r.createdAt, &r.cwd, &r.parentSession,
			&r.seedLength, &r.delegationDepth, &r.agentPreset, &r.live, &r.persisted,
			&r.seq, &r.typ, &r.time, &r.surface, &r.markedText, &r.documentLength,
			&r.matchCount,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// selectedDocumentsSQL is the common CTE prefix that produces a
// `matched` virtual table of all candidate documents (persisted +
// live) with `highlight()` markers around matches. Live-preferred:
// a session present in temp.live_sessions shadows its persisted
// counterpart via NOT EXISTS.
//
// Ends WITHOUT the closing `)` of the matched CTE — caller appends
// the SELECT / WHERE / LIMIT clause.
const selectedDocumentsSQL = `
WITH candidates AS (
	SELECT
		pd.session_id AS session_id,
		ps.version AS version,
		ps.created_at AS created_at,
		ps.cwd AS cwd,
		ps.parent_session AS parent_session,
		ps.seed_length AS seed_length,
		ps.delegation_depth AS delegation_depth,
		ps.agent_preset AS agent_preset,
		0 AS live,
		1 AS persisted,
		CAST(pd.seq AS INTEGER) AS seq,
		pd.type AS type,
		CAST(pd.time AS INTEGER) AS time,
		pd.surface AS surface,
		highlight(persisted_docs, 0, ?, ?) AS marked_text,
		CAST(pd.codepoint_length AS INTEGER) AS document_length
	FROM persisted_docs AS pd
	JOIN persisted_sessions AS ps ON ps.id = pd.session_id
	WHERE persisted_docs MATCH ?
		AND ? = 1
		AND NOT EXISTS (SELECT 1 FROM temp.live_sessions AS ls WHERE ls.id = pd.session_id)
	UNION ALL
	SELECT
		ld.session_id AS session_id,
		ls.version AS version,
		ls.created_at AS created_at,
		ls.cwd AS cwd,
		ls.parent_session AS parent_session,
		ls.seed_length AS seed_length,
		ls.delegation_depth AS delegation_depth,
		ls.agent_preset AS agent_preset,
		1 AS live,
		CASE WHEN ? = 1 THEN ls.persisted ELSE 0 END AS persisted,
		CAST(ld.seq AS INTEGER) AS seq,
		ld.type AS type,
		CAST(ld.time AS INTEGER) AS time,
		ld.surface AS surface,
		highlight(live_docs, 0, ?, ?) AS marked_text,
		CAST(ld.codepoint_length AS INTEGER) AS document_length
	FROM temp.live_docs AS ld
	JOIN temp.live_sessions AS ls ON ls.id = ld.session_id
	WHERE live_docs MATCH ?
), matched AS (
	SELECT *,
		(
			length(CAST(marked_text AS BLOB))
			- length(CAST(replace(marked_text, ?, '') AS BLOB))
		) / ? AS match_count
	FROM candidates`

// selectedDocumentsParamCount = number of bindings the CTE consumes.
const selectedDocumentsParamCount = 10

// selectedDocumentsParamValues returns the 10 binding values for the
// CTE in template order. query is quoted as one FTS5 phrase so query
// syntax stays inert data (dsh quoteFtsData).
func selectedDocumentsParamValues(query string, persistenceBound bool) []any {
	visible := int64(0)
	if persistenceBound {
		visible = 1
	}
	expr := quoteFTSPhrase(query)
	return []any{
		highlightStart,
		highlightEnd,
		expr,
		visible,
		visible,
		highlightStart,
		highlightEnd,
		expr,
		highlightStart,
		highlightMarkerByteLen,
	}
}

// highlightStart / highlightEnd are the FTS5 highlight markers (U+FDD0 /
// U+FDD1, Unicode noncharacters — guaranteed never to appear in user
// input, so the marked_text is safely reversible).
const (
	highlightStart         = "﷐"
	highlightEnd           = "﷑"
	highlightMarkerByteLen = int64(len(highlightStart))
)

// quoteFTSPhrase wraps query in FTS5 phrase delimiters and escapes
// inner double quotes so query syntax (quotes, OR, NEAR, *) is treated
// as data.
func quoteFTSPhrase(query string) string {
	escaped := strings.ReplaceAll(query, `"`, `""`)
	return `"` + escaped + `"`
}

// renderWhereClause renders an empty WHERE "" prefix when sql is empty,
// otherwise prepends "WHERE ".
func renderWhereClause(sqlText string) string {
	if sqlText == "" {
		return ""
	}
	return "WHERE " + sqlText
}

// renderAnd prepends " AND " when sqlText is non-empty.
func renderAnd(sqlText string) string {
	if sqlText == "" {
		return ""
	}
	return " AND " + sqlText
}

// assertPortableBindingCount rejects when the binding count exceeds
// SQLite's portable limit.
const portableBindingLimit = 32766

func assertPortableBindingCount(n int) error {
	if n > portableBindingLimit {
		return &SessionQueryError{
			Code:    CodeInvalidFilter,
			Message: fmt.Sprintf("session-search request exceeds SQLite's portable %d-variable limit; reduce filter values", portableBindingLimit),
		}
	}
	return nil
}

// makeSnippet renders a Unicode-code-point-bounded plain-text excerpt
// from a marked_text string (dsh makeSnippet). The match window is
// biased 1/3 before the first highlight match; the remainder reaches
// past; ellipses indicate where the window was clipped.
//
// If marked_text has no highlight spans, matchStart falls back to 0
// and the snippet is the first maxChars code points with a trailing
// ellipsis.
func makeSnippet(markedText string, maxChars int) string {
	if maxChars < 1 {
		return ""
	}
	clean, matchStart := normalizeMarkedText(markedText)
	runes := []rune(clean)
	if len(runes) <= maxChars {
		return clean
	}
	if maxChars == 1 {
		return "…"
	}
	matchedIndex := matchStart
	if matchedIndex >= len(runes) {
		matchedIndex = len(runes) - 1
	}
	if matchedIndex < 0 {
		matchedIndex = 0
	}

	// Reserve one ellipsis on each side by default. matchedIndex - maxChars/3
	// goes negative whenever the match falls within the first third of the
	// snippet window (dsh makeSnippet clamps this with Math.max(0, ...);
	// the Go port dropped the clamp, so runes[start:end] below panicked
	// with a negative start on any early-document match).
	start := matchedIndex - maxChars/3
	if start < 0 {
		start = 0
	}
	prefix := ""
	if start > 0 {
		prefix = "…"
		start++
	}
	suffix := "…"
	end := start + maxChars - lenRunes(prefix) - lenRunes(suffix)
	if end > len(runes) {
		end = len(runes)
		suffix = ""
		// Re-balance if the window reached the document end.
		extra := maxChars - lenRunes(prefix) - (end - start)
		if extra > 0 {
			newStart := end - (maxChars - lenRunes(prefix))
			if newStart > 0 {
				prefix = "…"
				start = newStart
			}
		}
	}
	// If the match is outside the chosen window, slide so the match
	// start is included.
	if matchedIndex >= end {
		newEnd := matchedIndex + 1
		if newEnd > len(runes) {
			newEnd = len(runes)
		}
		newStart := newEnd - maxChars
		if newStart < 0 {
			newStart = 0
		}
		start = newStart
		end = newEnd
		prefix = ""
		if start > 0 {
			prefix = "…"
		}
		suffix = ""
		if end < len(runes) {
			suffix = "…"
		}
		for end-start > maxChars {
			end--
		}
	}
	if start > end {
		start = end
	}
	return prefix + string(runes[start:end]) + suffix
}

// lenRunes is a tiny helper.
func lenRunes(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}

// normalizeMarkedText strips the FTS5 highlight markers, collapses
// whitespace runs to a single space, and reports the byte position of
// the first highlight span (used by makeSnippet to center the window).
func normalizeMarkedText(text string) (string, int) {
	var sb strings.Builder
	matchStart := -1
	for _, r := range text {
		if r == '﷐' {
			if matchStart == -1 {
				matchStart = sb.Len()
			}
			continue
		}
		if r == '﷑' {
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if sb.Len() == 0 {
				continue
			}
			last := rune(sb.String()[sb.Len()-1])
			if last == ' ' {
				continue
			}
			sb.WriteByte(' ')
			continue
		}
		sb.WriteRune(r)
	}
	s := sb.String()
	if len(s) > 0 && s[len(s)-1] == ' ' {
		s = s[:len(s)-1]
	}
	if matchStart == -1 {
		matchStart = 0
	}
	return s, matchStart
}

// rowToSessionHit converts one searchRow into the public SessionSearchHit.
func (e *Engine) rowToSessionHit(r searchRow) SessionSearchHit {
	return SessionSearchHit{
		Record: SessionRecord{
			Header:    rowToHeader(r),
			Live:      r.live == 1,
			Persisted: r.persisted == 1,
		},
		BestMatch: e.rowToEventHit(r),
	}
}

// rowToEventHit converts one searchRow into the public event hit.
func (e *Engine) rowToEventHit(r searchRow) SessionEventSearchHit {
	return SessionEventSearchHit{
		SessionID: r.sessionID,
		Seq:       r.seq,
		Type:      r.typ,
		Time:      r.time,
		Surface:   r.surface,
		Snippet:   makeSnippet(r.markedText, e.cfg.SnippetChars),
	}
}

// rowToHeader turns one searchRow into a SessionHeader. Nullable
// columns collapse to zero values; dsh parity rowHeader().
func rowToHeader(r searchRow) SessionHeader {
	h := SessionHeader{
		ID:        r.sessionID,
		CreatedAt: r.createdAt,
	}
	if r.cwd.Valid {
		h.Cwd = r.cwd.String
	}
	if r.parentSession.Valid {
		h.ParentSession = r.parentSession.String
	}
	if r.seedLength.Valid {
		h.SeedLength = int(r.seedLength.Int64)
	}
	if r.delegationDepth.Valid {
		h.DelegationDepth = int(r.delegationDepth.Int64)
	}
	if r.agentPreset.Valid {
		h.AgentPreset = r.agentPreset.String
	}
	return h
}
