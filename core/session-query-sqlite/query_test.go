package sessionquerysqlite

import (
	"strings"
	"testing"
)

// TestMakeSnippetEarlyMatchDoesNotPanic locks in a real production crash:
// any FTS5 highlight match within the first maxChars/3 code points of a
// long document drove matchedIndex - maxChars/3 negative, and the Go port
// (unlike dsh's Math.max(0, ...) clamp) sliced runes[start:end] with a
// negative start, panicking the whole HTTP request ("slice bounds out of
// range [-43:]"). Reproduced live via session.search RPC on a real corpus.
func TestMakeSnippetEarlyMatchDoesNotPanic(t *testing.T) {
	long := strings.Repeat("a", 500)
	marked := "﷐match﷑" + long
	got := makeSnippet(marked, 240)
	if !strings.Contains(got, "match") {
		t.Fatalf("snippet dropped the match: %q", got)
	}
	if strings.HasPrefix(got, "…") {
		t.Fatalf("snippet should not need a leading ellipsis for a document-start match: %q", got)
	}
}

func TestMakeSnippetShortDocReturnsWholeText(t *testing.T) {
	marked := "﷐hi﷑ there"
	got := makeSnippet(marked, 240)
	if got != "hi there" {
		t.Fatalf("got %q, want %q", got, "hi there")
	}
}

func TestMakeSnippetMatchNearDocumentEnd(t *testing.T) {
	long := strings.Repeat("b", 500)
	marked := long + "﷐match﷑"
	got := makeSnippet(marked, 240)
	if !strings.Contains(got, "match") {
		t.Fatalf("snippet dropped the match: %q", got)
	}
}

func TestMakeSnippetMaxCharsOne(t *testing.T) {
	if got := makeSnippet("﷐hi﷑ there", 1); got != "…" {
		t.Fatalf("got %q, want ellipsis", got)
	}
}
