// Package sessionquerysqlite is the Go port of
// @deepseek-ai/dsh-session-query-sqlite: ranked SQLite FTS5 full-text search
// across live and persisted session history. The FTS index lives in a
// separate disposable database (<home>/search-index.db by default); the
// session-persistence store is never opened here.
//
// Cross-platform: pure-Go driver (modernc.org/sqlite) keeps CGO_ENABLED=0
// builds working on Windows / Linux / macOS. The corpus-sync loop runs in a
// background goroutine and never blocks the agent loop — see
// CLAUDE.md §3.1 waterfall non-blocking discipline.
package sessionquerysqlite

import (
	"time"
)

// SessionEventSearchDocument is one searchable document derived from a
// session event (dsh SessionEventSearchDocument). text is the semantic
// extraction; the rest mirror the SessionEventRecord fields.
type SessionEventSearchDocument struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	Type      string `json:"type"`
	Time      int64  `json:"time"` // unix epoch milliseconds
	Surface   string `json:"surface"`
	Text      string `json:"text"`
}

// SessionEventSearchHit is one FTS5 result with a bounded snippet
// (dsh SessionEventSearchHit).
type SessionEventSearchHit struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	Type      string `json:"type"`
	Time      int64  `json:"time"`
	Surface   string `json:"surface"`
	Snippet   string `json:"snippet"`
}

// SessionRecord is one logical session with availability flags
// (dsh SessionRecord). live=true means id is in ctx.sessions;
// persisted=true means it appears in the persistence list.
type SessionRecord struct {
	Header    SessionHeader `json:"header"`
	Live      bool          `json:"live"`
	Persisted bool          `json:"persisted"`
}

// SessionHeader is the FTS5-indexed subset of session.Header — the
// columns the SELECT returns. Callers needing the full
// session.Header shape convert via sessionFromIndexedHeader().
type SessionHeader struct {
	ID              string `json:"id"`
	Version         int    `json:"version"`
	CreatedAt       int64  `json:"createdAt"`
	Cwd             string `json:"cwd,omitempty"`
	ParentSession   string `json:"parentSession,omitempty"`
	SeedLength      int    `json:"seedLength,omitempty"`
	DelegationDepth int    `json:"delegationDepth,omitempty"`
	AgentPreset     string `json:"agentPreset,omitempty"`
}

// SessionSearchHit groups one session with its strongest matching event
// (dsh SessionSearchHit). bestMatch is the per-session ranked hit.
type SessionSearchHit struct {
	Record    SessionRecord         `json:"record"`
	BestMatch SessionEventSearchHit `json:"bestMatch"`
}

// SessionSearchPage is one cursor-paginated result page
// (dsh SessionSearchPage<T>). nextCursor is absent on the final page.
type SessionSearchPage struct {
	Items      []SessionSearchHit `json:"items"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

// SessionEventSearchPage is one within-session search result page bound
// to the indexed target-session header (dsh SessionEventSearchPage).
type SessionEventSearchPage struct {
	Session    SessionHeader           `json:"session"`
	Items      []SessionEventSearchHit `json:"items"`
	NextCursor string                  `json:"nextCursor,omitempty"`
}

// SessionEventResultFilter is one metadata predicate a search request
// can apply before ranking (dsh SessionEventMetadataFilter — the
// full-text provider drops text filters). Lists within one clause are
// ORed; multiple clauses are ANDed.
type SessionEventResultFilter struct {
	Kind   string   `json:"kind"`             // "seq" | "time" | "type" | "surface"
	Values []string `json:"values,omitempty"` // for "type" / "surface"
	From   *int64   `json:"from,omitempty"`   // inclusive lower bound (seq/time)
	To     *int64   `json:"to,omitempty"`     // inclusive upper bound (seq/time)
}

// SessionResultFilter is one logical-session predicate
// (dsh SessionResultFilter).
type SessionResultFilter struct {
	Kind   string   `json:"kind"`             // "id" | "cwd" | "parent" | "availability"
	Values []string `json:"values,omitempty"` // id / cwd / parent
	From   *int64   `json:"from,omitempty"`   // created-at lower bound
	To     *int64   `json:"to,omitempty"`     // created-at upper bound
}

// SessionSearchRequest is the cross-session full-text query (dsh
// SessionSearchRequest). All fields are optional except Query.
type SessionSearchRequest struct {
	Query          string                     `json:"query"`
	SessionFilters []SessionResultFilter      `json:"sessionFilters,omitempty"`
	EventFilters   []SessionEventResultFilter `json:"eventFilters,omitempty"`
	Limit          int                        `json:"limit,omitempty"`
	Cursor         string                     `json:"cursor,omitempty"`
}

// SessionEventSearchRequest is the within-session full-text query
// (dsh SessionEventSearchRequest).
type SessionEventSearchRequest struct {
	SessionID string                     `json:"sessionId"`
	Query     string                     `json:"query"`
	Filters   []SessionEventResultFilter `json:"filters,omitempty"`
	Limit     int                        `json:"limit,omitempty"`
	Cursor    string                     `json:"cursor,omitempty"`
}

// NormalizedSessionRequest is the validated cross-session query with
// defaulted limit and trimmed query.
type NormalizedSessionRequest struct {
	Query          string
	SessionFilters []SessionResultFilter
	EventFilters   []SessionEventResultFilter
	Limit          int
	Cursor         string
}

// NormalizedEventRequest is the validated within-session query.
type NormalizedEventRequest struct {
	SessionID string
	Query     string
	Filters   []SessionEventResultFilter
	Limit     int
	Cursor    string
}

// QueryLimits carries the configured default/max page sizes.
type QueryLimits struct {
	DefaultLimit int
	MaxLimit     int
}

// OpenAt controls when the SQLite module opens
// (dsh OpenAt). 'never' disables search entirely while exact reads stay
// available via the inherited base service.
type OpenAt string

const (
	OpenAtStartup     OpenAt = "startup"
	OpenAtFirstSearch OpenAt = "first-search"
	OpenAtNever       OpenAt = "never"
)

// JournalMode is the SQLite journal mode (dsh JournalMode).
type JournalMode string

const (
	JournalWal      JournalMode = "wal"
	JournalDelete   JournalMode = "delete"
	JournalTruncate JournalMode = "truncate"
	JournalPersist  JournalMode = "persist"
)

// ResolvedConfig is the validated and defaulted SQLite backend
// configuration. Always populate via resolveConfig() before passing to
// openSearchDatabase().
type ResolvedConfig struct {
	Path                     string
	OpenAt                   OpenAt
	JournalMode              JournalMode
	DefaultLimit             int
	MaxLimit                 int
	SnippetChars             int
	ReadWindowMax            int
	PersistedReadConcurrency int
	PreparedSessionCacheSize int
}

// IndexedPersistedRow mirrors the persisted_sessions row read by the
// reconciler. Revision is the persistence.Store file revision (size +
// mtime). Generation is bumped on every durable replace.
type IndexedPersistedRow struct {
	ID         string
	Revision   string
	Generation int64
}

// IndexedLiveRow mirrors the temp.live_sessions row. fingerprint is a
// sha256 of header+events; persisted=1 when the live session also has a
// persisted copy on disk.
type IndexedLiveRow struct {
	ID          string
	Fingerprint string
	Persisted   bool
	Generation  int64
}

// GenerationStaleMarker is the sentinel cursor generation emitted by
// encodeCursor for stale-cursor tests (dsh STALE_CURSOR contract).
const GenerationStaleMarker = "stale"

// maxSearchResults is the application-level cap on per-page results
// (dsh SQLITE_MAX_PAGE_LIMIT). Anything above this would risk SQLite
// integer overflow on the LIMIT placeholder binding.
const MaxSearchPageLimit = 1<<53 - 1 // Number.MAX_SAFE_INTEGER

// _ silences unused-import lints for time when callers ignore remove packages.
var _ = time.Now
