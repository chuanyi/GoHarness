package sessionquery

import (
	"strings"
	"testing"

	"go-harness/core/session"
)

// (no sessionGetter fake — Service.collectSources is exercised by the
// end-to-end smoke harness, not by unit tests, because constructing a
// real *session.Session with arbitrary events requires surviving the
// surface fold. Unit tests pin the Search function in isolation.)
var _ = session.NewStore

// makeEvents builds a SourceSession's events list (alternating
// user/assistant messages). We bypass session.Session construction
// entirely — the search operates on the events slice alone, and a
// surface fold's invariants belong to the durable-log layer (which
// would silently drop our test messages otherwise).
func makeEvents(id string, msgs ...string) SourceSession {
	events := make([]session.Event, 0, len(msgs))
	for i, m := range msgs {
		role := "user/message"
		if i%2 == 1 {
			role = "assistant/message"
		}
		events = append(events, session.Event{
			Seq:  int64(i),
			Type: role,
			Data: map[string]any{
				"turn": i/2 + 1,
				"step": 0,
				"content": []any{
					map[string]any{"type": "text", "text": m},
				},
			},
		})
	}
	return SourceSession{ID: id, Events: events}
}

// TestSearch_LiveOnlySingleMatch covers the simplest path: a single
// session, a single matching row, scope=current restricted.
func TestSearch_LiveOnlySingleMatch(t *testing.T) {
	s := makeEvents("s-1", "hello world", "greetings")
	q := Query{
		Text:           "greetings",
		Limit:          10,
		Scope:          "current",
		CurrentSession: "s-1",
		Sources:        []SourceSession{s},
	}
	hits := Search(q)
	if len(hits) != 1 {
		t.Fatalf("want 1 hit, got %d: %+v", len(hits), hits)
	}
	if hits[0].Role != "assistant" || hits[0].SessionID != "s-1" {
		t.Fatalf("hit shape wrong: %+v", hits[0])
	}
	if !strings.Contains(hits[0].Snippet, "greetings") {
		t.Fatalf("snippet should contain needle: %q", hits[0].Snippet)
	}
}

// TestSearch_CaseInsensitive proves the substring is lower-cased
// before comparison (the model tool wording advertises case-insensitivity).
func TestSearch_CaseInsensitive(t *testing.T) {
	s := makeEvents("s-1", "DeepSeek-Harness")
	q := Query{Text: "deepseek-harness", Limit: 10, Scope: "all", Sources: []SourceSession{s}}
	hits := Search(q)
	if len(hits) != 1 {
		t.Fatalf("want 1 hit, got %d", len(hits))
	}
}

// TestSearch_LimitTruncates proves the limit field actually constrains
// the result set, even when many rows match.
func TestSearch_LimitTruncates(t *testing.T) {
	msgs := make([]string, 25)
	for i := range msgs {
		msgs[i] = "needle line"
	}
	s := makeEvents("s-1", msgs...)
	q := Query{Text: "needle", Limit: 5, Scope: "all", Sources: []SourceSession{s}}
	hits := Search(q)
	if len(hits) != 5 {
		t.Fatalf("want 5 hits (limit), got %d", len(hits))
	}
}

// TestSearch_ScopeCurrentExcludesOthers covers the scope=current guard:
// other sessions must not appear even if they match.
func TestSearch_ScopeCurrentExcludesOthers(t *testing.T) {
	s1 := makeEvents("s-1", "alpha")
	s2 := makeEvents("s-2", "alpha bravo")
	q := Query{
		Text: "alpha", Limit: 10, Scope: "current", CurrentSession: "s-1",
		Sources: []SourceSession{s1, s2},
	}
	hits := Search(q)
	for _, h := range hits {
		if h.SessionID != "s-1" {
			t.Fatalf("scope=current leaked session %q", h.SessionID)
		}
	}
}

// TestSearch_NoMatchReturnsEmpty is a contract: the model tool returns
// an empty hit list rather than erroring when the corpus has no rows
// containing the needle. Errors are reserved for tool-input violations.
func TestSearch_NoMatchReturnsEmpty(t *testing.T) {
	s := makeEvents("s-1", "hello")
	q := Query{Text: "absent", Limit: 10, Scope: "all", Sources: []SourceSession{s}}
	hits := Search(q)
	if len(hits) != 0 {
		t.Fatalf("want 0 hits, got %d", len(hits))
	}
}

// TestSearch_EmptyQueryShortCircuits: an empty query is a programming
// error from the model and we return nil so the caller does not see a
// bogus all-hits result.
func TestSearch_EmptyQueryShortCircuits(t *testing.T) {
	q := Query{Text: "   ", Limit: 10, Scope: "all"}
	hits := Search(q)
	if len(hits) != 0 {
		t.Fatalf("want 0 hits for empty query, got %d", len(hits))
	}
}

// TestSearch_RankByScoreDesc proves that two sessions with different
// match counts are ordered score-desc: the dense match wins even if
// the sparse match has a higher seq.
func TestSearch_RankByScoreDesc(t *testing.T) {
	dense := makeEvents("s-dense",
		"needle one", "needle two", "needle three", "needle four",
	)
	sparse := makeEvents("s-sparse", "needle five")
	q := Query{Text: "needle", Limit: 10, Scope: "all", Sources: []SourceSession{dense, sparse}}
	hits := Search(q)
	if len(hits) < 2 {
		t.Fatalf("want at least 2 hits, got %d", len(hits))
	}
	if hits[0].SessionID != "s-dense" {
		t.Fatalf("dense should rank first by score, got %q", hits[0].SessionID)
	}
}

// TestSnippet_CentredOnMatch proves the snippet window is centered on
// the first occurrence and truncated cleanly when the text is short.
func TestSnippet_CentredOnMatch(t *testing.T) {
	s := makeEvents("s-1", "a b c d needle e f g h")
	q := Query{Text: "needle", Limit: 10, Scope: "all", Sources: []SourceSession{s}}
	hits := Search(q)
	if len(hits) != 1 {
		t.Fatalf("want 1 hit, got %d", len(hits))
	}
	if !strings.Contains(hits[0].Snippet, "needle") {
		t.Fatalf("snippet should contain needle: %q", hits[0].Snippet)
	}
}

// TestSnippet_ShortTextNoEllipsis proves a short matching text is
// returned verbatim without ellipsis (the snippet helper only
// truncates when the text is longer than maxLen).
func TestSnippet_ShortTextNoEllipsis(t *testing.T) {
	s := makeEvents("s-1", "needle in haystack")
	q := Query{Text: "needle", Limit: 10, Scope: "all", Sources: []SourceSession{s}}
	hits := Search(q)
	if len(hits) != 1 {
		t.Fatalf("want 1 hit, got %d", len(hits))
	}
	if strings.HasSuffix(hits[0].Snippet, "...") || strings.HasPrefix(hits[0].Snippet, "...") {
		t.Fatalf("short snippet should not be ellipsised: %q", hits[0].Snippet)
	}
}
