// Smoke test: open an in-memory engine, populate live sessions via
// direct INSERTs, run SearchSessions + SearchEvents + cursor paging.
// The corpus-sync logic is exercised separately via the reconcile
// unit tests.

package sessionquerysqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// newMemoryEngine opens a fresh in-memory engine for tests.
func newMemoryEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := ResolvedConfig{
		Path:         filepath.Join(dir, "idx.db"),
		OpenAt:       OpenAtStartup,
		JournalMode:  JournalWal,
		DefaultLimit: 10,
		MaxLimit:     100,
		SnippetChars: 240,
	}
	eng := NewEngine(nil, cfg)
	if err := eng.Open(); err != nil {
		t.Fatalf("open: %v", err)
	}
	return eng
}

// insertLiveSession writes a live session + its docs into the engine.
func insertLiveSession(t *testing.T, eng *Engine, id, cwd string, events []string) {
	t.Helper()
	db, err := eng.currentDB()
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO temp.live_sessions
			(id, version, created_at, cwd, parent_session, seed_length, delegation_depth, agent_preset, fingerprint, persisted, generation)
		VALUES (?, 0, 0, ?, '', 0, 0, '', ?, 0, 1)
	`, id, cwd, "fp-"+id); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	for i, ev := range events {
		text := ev
		if _, err := db.Exec(`
			INSERT INTO temp.live_docs (text, session_id, seq, type, time, surface, codepoint_length)
			VALUES (?, ?, ?, 'user/message', 0, 'current', ?)
		`, text, id, int64(i), int64(len(text))); err != nil {
			t.Fatalf("insert doc %d: %v", i, err)
		}
	}
}

// TestSearch_HitsSingleToken: smoke test that the FTS5 round-trip works.
func TestSearch_HitsSingleToken(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	insertLiveSession(t, eng, "s-1", "/work", []string{"hello world", "goodbye"})

	page, err := eng.SearchSessions(context.Background(), SessionSearchRequest{
		Query: "hello",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("want 1 hit, got %d", len(page.Items))
	}
	if page.Items[0].Record.Header.ID != "s-1" {
		t.Fatalf("want s-1, got %q", page.Items[0].Record.Header.ID)
	}
	if !strings.Contains(page.Items[0].BestMatch.Snippet, "hello") {
		t.Fatalf("snippet missing match: %q", page.Items[0].BestMatch.Snippet)
	}
}

// TestSearch_NoMatchReturnsEmpty: empty result for absent query.
func TestSearch_NoMatchReturnsEmpty(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	insertLiveSession(t, eng, "s-1", "/work", []string{"hello world"})

	page, err := eng.SearchSessions(context.Background(), SessionSearchRequest{
		Query: "absent",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("want 0 hits, got %d", len(page.Items))
	}
}

// TestSearch_DisabledEngineReturnsSEARCH_DISABLED.
func TestSearch_DisabledEngineReturnsSEARCH_DISABLED(t *testing.T) {
	cfg := ResolvedConfig{Path: ":memory:", OpenAt: OpenAtNever}
	eng := NewEngine(nil, cfg)
	_, err := eng.SearchSessions(context.Background(), SessionSearchRequest{
		Query: "anything",
		Limit: 10,
	})
	if err == nil {
		t.Fatalf("want error, got nil")
	}
	if !strings.Contains(err.Error(), "SESSION_QUERY_SEARCH_DISABLED") {
		t.Fatalf("want SEARCH_DISABLED, got %v", err)
	}
}

// TestSearch_CursorRoundTrip: encode a cursor, decode it, verify the
// offset survives.
func TestSearch_CursorRoundTrip(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	cur := encodeCursor(cursorPayloadV1{
		Version:     1,
		Instance:    eng.instID,
		Scope:       "sessions",
		Fingerprint: "fp-test",
		Generation:  "main:5:true",
		Offset:      42,
	})
	offset, err := decodeCursor(cur, eng.instID, "sessions", "fp-test", "main:5:true")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if offset != 42 {
		t.Fatalf("want offset 42, got %d", offset)
	}
}

// TestSearch_CursorStaleGeneration: a cursor whose generation no
// longer matches returns STALE_CURSOR.
func TestSearch_CursorStaleGeneration(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	cur := encodeCursor(cursorPayloadV1{
		Version:     1,
		Instance:    eng.instID,
		Scope:       "sessions",
		Fingerprint: "fp-test",
		Generation:  "main:1",
		Offset:      10,
	})
	_, err := decodeCursor(cur, eng.instID, "sessions", "fp-test", "main:2")
	if err == nil {
		t.Fatalf("want STALE_CURSOR error, got nil")
	}
	if !strings.Contains(err.Error(), "SESSION_QUERY_STALE_CURSOR") {
		t.Fatalf("want STALE_CURSOR, got %v", err)
	}
}

// TestSearch_RejectsEmptyQuery: empty query is a SESSION_QUERY_INVALID_QUERY.
func TestSearch_RejectsEmptyQuery(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	_, err := eng.SearchSessions(context.Background(), SessionSearchRequest{
		Query: "",
		Limit: 10,
	})
	if err == nil {
		t.Fatalf("want error, got nil")
	}
	if !strings.Contains(err.Error(), "SESSION_QUERY_INVALID_QUERY") {
		t.Fatalf("want INVALID_QUERY error, got %v", err)
	}
}

// TestSchema_OpensFreshDatabase: a fresh DB builds the schema.
func TestSchema_OpensFreshDatabase(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	db, err := eng.currentDB()
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type IN ('table','view') ORDER BY name")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	want := []string{"persisted_docs", "persisted_sessions", "search_state"}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	for _, w := range want {
		if !have[w] {
			t.Fatalf("missing table %q (have %v)", w, names)
		}
	}
}

// TestSchema_ApplicationIdStamped: opening creates the application_id.
func TestSchema_ApplicationIdStamped(t *testing.T) {
	eng := newMemoryEngine(t)
	defer eng.Close()
	db, err := eng.currentDB()
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	var appID int
	row := db.QueryRow("PRAGMA application_id")
	if err := row.Scan(&appID); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if appID != ApplicationID {
		t.Fatalf("want application_id=%x, got %x", ApplicationID, appID)
	}
}

// TestSearch_FilterPredicateBudget: a request with >14 predicates
// is rejected up-front.
func TestSearch_FilterPredicateBudget(t *testing.T) {
	filters := make([]SessionResultFilter, 20)
	for i := range filters {
		filters[i] = SessionResultFilter{Kind: "id", Values: []string{"x"}}
	}
	_, _, err := buildSessionWhere(filters, nil)
	if err == nil {
		t.Fatalf("want budget error, got nil")
	}
	if !strings.Contains(err.Error(), "outer-predicate budget") {
		t.Fatalf("want budget error, got %v", err)
	}
}
