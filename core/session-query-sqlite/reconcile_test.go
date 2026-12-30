// Reconcile over a persisted corpus: unchanged logs are never re-read
// (revision = file size + mtime), changed / deleted logs are synced, and
// sessions with a live owner are indexed from memory only.

package sessionquerysqlite

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
)

type corpusFixture struct {
	t       *testing.T
	pst     *persistence.Store
	writer  *session.Store // owns sessions written to disk (not live to the engine)
	eng     *Engine
	liveCtx *cordis.Context
}

func newCorpusFixture(t *testing.T, live *session.Store) *corpusFixture {
	t.Helper()
	dir := t.TempDir()
	wctx := cordis.New()
	f := &corpusFixture{
		t:      t,
		pst:    persistence.NewStore(wctx, filepath.Join(dir, "sessions")),
		writer: session.NewStore(wctx),
	}
	var ectx *cordis.Context
	if live != nil {
		ectx = cordis.New()
		if _, err := ectx.Provide("sessions", live, nil); err != nil {
			t.Fatalf("provide sessions: %v", err)
		}
	}
	f.eng = NewEngine(ectx, ResolvedConfig{
		Path:         filepath.Join(dir, "idx.db"),
		OpenAt:       OpenAtStartup,
		JournalMode:  JournalWal,
		DefaultLimit: 10,
		MaxLimit:     100,
		SnippetChars: 240,
	})
	f.eng.SetPersistence(f.pst)
	if err := f.eng.Open(); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = f.eng.Close() })
	return f
}

func appendUserText(sess *session.Session, text string) {
	sess.Append("user/message", map[string]any{
		"turn": 1, "step": 0,
		"content": []any{map[string]any{"type": "text", "text": text}},
	})
}

// persist writes a session with one user message to disk.
func (f *corpusFixture) persist(id, text string) *session.Session {
	f.t.Helper()
	sess := f.writer.Prepare(id, session.PrepareOptions{Cwd: "/work"})
	appendUserText(sess, text)
	f.checkpoint(sess)
	return sess
}

func (f *corpusFixture) checkpoint(sess *session.Session) {
	f.t.Helper()
	f.pst.Track(sess)
	if err := f.pst.Checkpoint(sess.ID()); err != nil {
		f.t.Fatalf("checkpoint %s: %v", sess.ID(), err)
	}
}

// corruptKeepingRevision overwrites the log with same-length garbage and
// restores its mtime: the revision is unchanged, but any cold read fails.
func (f *corpusFixture) corruptKeepingRevision(id string) {
	f.t.Helper()
	path := f.pst.FilePath(id)
	fi, err := os.Stat(path)
	if err != nil {
		f.t.Fatal(err)
	}
	junk := make([]byte, fi.Size())
	for i := range junk {
		junk[i] = 'x'
	}
	if err := os.WriteFile(path, junk, 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *corpusFixture) hits(query string) []string {
	f.t.Helper()
	page, err := f.eng.SearchSessions(context.Background(), SessionSearchRequest{Query: query, Limit: 10})
	if err != nil {
		f.t.Fatalf("search %q: %v", query, err)
	}
	ids := make([]string, 0, len(page.Items))
	for _, it := range page.Items {
		ids = append(ids, it.Record.Header.ID)
	}
	return ids
}

func wantHits(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("hits = %v, want %v", got, want)
	}
	seen := map[string]bool{}
	for _, id := range got {
		seen[id] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("hits = %v, want %v", got, want)
		}
	}
}

// An unchanged persisted log must not be cold-read again: corrupting its
// bytes while keeping size + mtime leaves search working (the old
// fingerprint-based observation re-parsed every log on every reconcile).
// More sessions than the persistence cold-cache capacity, so a cached
// parse cannot mask a re-read.
func TestReconcile_UnchangedPersistedLogIsNotReread(t *testing.T) {
	f := newCorpusFixture(t, nil)
	ids := []string{"p-1", "p-2", "p-3", "p-4", "p-5", "p-6", "p-7", "p-8"}
	f.persist(ids[0], "alpha kiwi")
	for _, id := range ids[1:] {
		f.persist(id, "beta mango "+id)
	}

	wantHits(t, f.hits("kiwi"), "p-1")

	for _, id := range ids {
		f.corruptKeepingRevision(id)
	}
	wantHits(t, f.hits("kiwi"), "p-1")
	wantHits(t, f.hits("mango"), ids[1:]...)
}

// A rewritten log (new revision) is re-indexed; a removed log is dropped.
func TestReconcile_ChangedAndDeletedLogsSync(t *testing.T) {
	f := newCorpusFixture(t, nil)
	s1 := f.persist("p-1", "alpha kiwi")
	f.persist("p-2", "beta mango")
	wantHits(t, f.hits("kiwi"), "p-1")

	appendUserText(s1, "gamma papaya")
	// mtime granularity: make sure the rewrite is observable even when
	// the size happened to match.
	time.Sleep(10 * time.Millisecond)
	f.checkpoint(s1)
	wantHits(t, f.hits("papaya"), "p-1")

	if err := os.Remove(f.pst.FilePath("p-2")); err != nil {
		t.Fatal(err)
	}
	wantHits(t, f.hits("mango"))
}

// A persisted session that is also live is indexed from memory; its
// cold log is not read (dsh skips work already shadowed by a live owner).
func TestReconcile_LiveOwnerSkipsColdRead(t *testing.T) {
	live := session.NewStore(cordis.New())
	f := newCorpusFixture(t, live)
	f.persist("p-1", "alpha kiwi")
	f.corruptKeepingRevision("p-1") // never indexed: any cold read would fail

	owner := live.Prepare("p-1", session.PrepareOptions{Cwd: "/work"})
	appendUserText(owner, "alpha kiwi live")

	wantHits(t, f.hits("kiwi"), "p-1")
}

func TestExpandPath_GoharnessHomeFallsBackToHomeService(t *testing.T) {
	t.Setenv("GOHARNESS_HOME", "")
	got := expandPath("${GOHARNESS_HOME}/search-index.db", filepath.FromSlash("/home/u/.go-harness"))
	if want := filepath.FromSlash("/home/u/.go-harness") + "/search-index.db"; got != want {
		t.Fatalf("expandPath = %q, want %q", got, want)
	}
	t.Setenv("GOHARNESS_HOME", "/custom")
	if got := expandPath("${GOHARNESS_HOME}/x.db", "/ignored"); got != "/custom/x.db" {
		t.Fatalf("env must win: %q", got)
	}
}
