// End-to-end integration test: build a real session.Store, feed events,
// write the FTS5 index directly, query via the public SearchSessions path,
// verify hits + filters + cursor paging.
//
// Tests bypass reconcile (use searchDirectForTest) so they exercise the
// FTS5 plumbing without relying on cordis service registration. Reconcile
// itself is covered by smoke_test.go's no-cordis-ctx path.

package sessionquerysqlite

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
)

// searchDirectForTest runs SearchSessions without reconcile (the
// integration tests populate the index directly).
func (e *Engine) searchDirectForTest(req SessionSearchRequest) (SessionSearchPage, error) {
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
		offset := 0
		if normalized.Cursor != "" {
			fp := requestFingerprintSession(normalized)
			offset, err = decodeCursor(normalized.Cursor, e.instID, "sessions", fp, generationStringForBinding(e))
			if err != nil {
				return err
			}
		}
		rows, err := e.querySessions(db, normalized, false, offset)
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
				Generation:  generationStringForBinding(e),
				Offset:      offset + normalized.Limit,
			})
		}
		return nil
	})
	return out, err
}

func generationStringForBinding(e *Engine) string {
	e.genMu.Lock()
	defer e.genMu.Unlock()
	return fmtGen(e.globalGeneration)
}

func fmtGen(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// populateIndex inserts one session + its docs into the engine's index.
func populateIndex(t *testing.T, eng *Engine, sess *session.Session) {
	t.Helper()
	db, err := eng.currentDB()
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	header := sess.Header()
	events := sess.Events()
	if _, err := db.Exec(`
		INSERT INTO temp.live_sessions
			(id, version, created_at, cwd, parent_session, seed_length, delegation_depth, agent_preset, fingerprint, persisted, generation)
		VALUES (?, 0, ?, ?, '', 0, 0, '', ?, 0, 1)
	`, header.ID, header.CreatedAt, header.Cwd, "fp-"+header.ID); err != nil {
		t.Fatalf("insert session %s: %v", header.ID, err)
	}
	for _, ev := range events {
		text := extractText(ev)
		if text == "" {
			continue
		}
		if _, err := db.Exec(`
			INSERT INTO temp.live_docs (text, session_id, seq, type, time, surface, codepoint_length)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, text, header.ID, ev.Seq, ev.Type, ev.Time, surfaceOf(ev), int64(len([]rune(text)))); err != nil {
			t.Fatalf("insert doc %d: %v", ev.Seq, err)
		}
	}
}

// TestIntegration_FTS5OverLiveCorpus: build a session, append a known
// keyword, call SearchSessions, verify the hit is found.
func TestIntegration_FTS5OverLiveCorpus(t *testing.T) {
	cordisCtx := cordis.New()
	store := session.NewStore(cordisCtx)

	sess := store.Prepare("sess-itest-1", session.PrepareOptions{Cwd: "/work/dirA"})
	sess.Append("user/message", map[string]any{
		"turn": 1, "step": 0,
		"content": []any{
			map[string]any{"type": "text", "text": "Tell me about deepseek-harness FTS5 corpus sync."},
		},
	})
	sess.Append("assistant/message", map[string]any{
		"turn": 1, "step": 0,
		"message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "text", "text": "Sure — FTS5 indexes user/assistant/tool events in a dedicated SQLite database."},
			},
		},
	})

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
	defer eng.Close()

	populateIndex(t, eng, sess)

	page, err := eng.searchDirectForTest(SessionSearchRequest{
		Query: "FTS5",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("want 1 hit, got %d", len(page.Items))
	}
	if page.Items[0].Record.Header.ID != "sess-itest-1" {
		t.Fatalf("want sess-itest-1, got %q", page.Items[0].Record.Header.ID)
	}
	if !strings.Contains(page.Items[0].BestMatch.Snippet, "FTS5") {
		t.Fatalf("snippet missing match: %q", page.Items[0].BestMatch.Snippet)
	}

	// "deepseek-harness" still hits, but in the user message.
	page2, err := eng.searchDirectForTest(SessionSearchRequest{
		Query: "deepseek-harness",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("search2: %v", err)
	}
	if len(page2.Items) != 1 {
		t.Fatalf("want 1 hit for 'deepseek-harness', got %d", len(page2.Items))
	}

	_ = time.Now
	_ = cordisCtx
}

// TestIntegration_CwdFilterNarrowsHits: cwd filter excludes other workspaces.
func TestIntegration_CwdFilterNarrowsHits(t *testing.T) {
	cordisCtx := cordis.New()
	store := session.NewStore(cordisCtx)

	s1 := store.Prepare("s1", session.PrepareOptions{Cwd: "/work/A"})
	s1.Append("user/message", map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "topic one"}},
	})
	s2 := store.Prepare("s2", session.PrepareOptions{Cwd: "/work/B"})
	s2.Append("user/message", map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "topic two"}},
	})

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
	defer eng.Close()
	populateIndex(t, eng, s1)
	populateIndex(t, eng, s2)

	page, err := eng.searchDirectForTest(SessionSearchRequest{
		Query: "topic",
		Limit: 10,
		SessionFilters: []SessionResultFilter{
			{Kind: "cwd", Values: []string{"/work/A"}},
		},
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("want 1 hit (cwd=A), got %d", len(page.Items))
	}
	if page.Items[0].Record.Header.ID != "s1" {
		t.Fatalf("want s1, got %q", page.Items[0].Record.Header.ID)
	}

	page2, err := eng.searchDirectForTest(SessionSearchRequest{
		Query: "topic",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("search2: %v", err)
	}
	if len(page2.Items) != 2 {
		t.Fatalf("want 2 hits (no filter), got %d", len(page2.Items))
	}
}

// TestIntegration_CursorPaging: limit + cursor return the second page.
func TestIntegration_CursorPaging(t *testing.T) {
	cordisCtx := cordis.New()
	store := session.NewStore(cordisCtx)

	sessions := make([]*session.Session, 0, 5)
	for i := 0; i < 5; i++ {
		s := store.Prepare(strings.Repeat("x", i+1), session.PrepareOptions{Cwd: "/work"})
		s.Append("user/message", map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "match needle text"}},
		})
		sessions = append(sessions, s)
	}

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
	defer eng.Close()
	for _, sess := range sessions {
		populateIndex(t, eng, sess)
	}

	page1, err := eng.searchDirectForTest(SessionSearchRequest{
		Query: "needle",
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1.Items) != 2 {
		t.Fatalf("page1 want 2, got %d", len(page1.Items))
	}
	if page1.NextCursor == "" {
		t.Fatalf("page1 want cursor for paging")
	}

	page2, err := eng.searchDirectForTest(SessionSearchRequest{
		Query:  "needle",
		Limit:  2,
		Cursor: page1.NextCursor,
	})
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(page2.Items) != 2 {
		t.Fatalf("page2 want 2, got %d", len(page2.Items))
	}
	if page2.NextCursor == "" {
		t.Fatalf("page2 want cursor for next page")
	}

	page3, err := eng.searchDirectForTest(SessionSearchRequest{
		Query:  "needle",
		Limit:  2,
		Cursor: page2.NextCursor,
	})
	if err != nil {
		t.Fatalf("page3: %v", err)
	}
	if len(page3.Items) != 1 {
		t.Fatalf("page3 want 1, got %d", len(page3.Items))
	}
	if page3.NextCursor != "" {
		t.Fatalf("page3 want no cursor (final page), got %q", page3.NextCursor)
	}
}
