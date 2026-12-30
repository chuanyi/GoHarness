package toolweb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go-harness/core/web"
	"go-harness/util/losslessjson"
)

func TestParseSearchArgs_AcceptsValid(t *testing.T) {
	args := losslessjson.MustUnmarshal([]byte(`{"queries": ["foo", "bar"]}`))
	got, err := parseSearchArgs(args, 4)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(got) != 2 || got[0] != "foo" || got[1] != "bar" {
		t.Fatalf("got %v", got)
	}
}

func TestParseSearchArgs_CollapsesDuplicates(t *testing.T) {
	args := losslessjson.MustUnmarshal([]byte(`{"queries": ["foo", "foo", "bar"]}`))
	got, err := parseSearchArgs(args, 4)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
}

func TestParseSearchArgs_RejectsEmpty(t *testing.T) {
	args := losslessjson.MustUnmarshal([]byte(`{"queries": []}`))
	_, err := parseSearchArgs(args, 4)
	if err == nil {
		t.Fatalf("expected error for empty queries")
	}
}

func TestParseSearchArgs_RejectsOverLimit(t *testing.T) {
	args := losslessjson.MustUnmarshal([]byte(`{"queries": ["a", "b", "c"]}`))
	_, err := parseSearchArgs(args, 2)
	if err == nil {
		t.Fatalf("expected error for too many queries")
	}
}

func TestParseSearchArgs_RejectsBlank(t *testing.T) {
	args := losslessjson.MustUnmarshal([]byte(`{"queries": ["foo", "  "]}`))
	_, err := parseSearchArgs(args, 4)
	if err == nil {
		t.Fatalf("expected error for blank query")
	}
}

func TestMergeSearchResults_DedupesAndTruncates(t *testing.T) {
	r1 := web.WebSearchResult{Sources: []web.WebSearchSource{
		{URL: "https://a/"},
		{URL: "https://b/"},
		{URL: "https://c/"},
	}}
	r2 := web.WebSearchResult{Sources: []web.WebSearchSource{
		{URL: "https://a/"}, // dup
		{URL: "https://d/"},
	}}
	got := mergeSearchResults([]web.WebSearchResult{r1, r2}, 3)
	if len(got.Sources) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got.Sources), got.Sources)
	}
	// Round-robin pulls with cap=3 across 2 queries, dedupe applied
	// per-query up-front so queues are disjoint:
	//   r1 queue: [a, b, c]
	//   r2 queue: [d]
	//   Round 1: r1 → [a], r2 → [d]      → [a, d]
	//   Round 2: r1 → [b], r2 (empty)    → [a, d, b]   cap reached
	// `c` is the dropped one; Truncated must be true.
	urls := map[string]bool{}
	for _, s := range got.Sources {
		urls[s.URL] = true
	}
	for _, want := range []string{"https://a/", "https://b/", "https://d/"} {
		if !urls[want] {
			t.Errorf("missing %s in merged result: %+v", want, got.Sources)
		}
	}
	if !got.Truncated {
		t.Errorf("Truncated should be true (4 unique URLs but cap is 3)")
	}
}

func TestMergeSearchResults_NoTruncationWhenUnderCap(t *testing.T) {
	r1 := web.WebSearchResult{Sources: []web.WebSearchSource{{URL: "https://a/"}}}
	r2 := web.WebSearchResult{Sources: []web.WebSearchSource{{URL: "https://b/"}}}
	got := mergeSearchResults([]web.WebSearchResult{r1, r2}, 8)
	if len(got.Sources) != 2 {
		t.Fatalf("len = %d, want 2", len(got.Sources))
	}
	if got.Truncated {
		t.Fatalf("Truncated should be false (2 sources under cap 8)")
	}
}

func TestMergeSearchResults_CarriesContent(t *testing.T) {
	content := "the answer"
	r1 := web.WebSearchResult{}
	r2 := web.WebSearchResult{Content: &content}
	got := mergeSearchResults([]web.WebSearchResult{r1, r2}, 8)
	if got.Content == nil || *got.Content != "the answer" {
		t.Fatalf("Content = %+v", got.Content)
	}
}

func TestRunSearchQueries_SingleQueryDelegates(t *testing.T) {
	rt := NewTestRuntimeForToolWeb()
	rt.RegisterSearchProvider(&fakeProvider{id: "p", maxResults: 2, sources: []web.WebSearchSource{
		{URL: "https://x/"},
	}})
	got, err := runSearchQueries(context.Background(), []string{"q"}, rt, 2)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(got.Sources) != 1 || got.Sources[0].URL != "https://x/" {
		t.Fatalf("got %+v", got)
	}
}

func TestRunSearchQueries_FirstFailureAborts(t *testing.T) {
	rt := NewTestRuntimeForToolWeb()
	rt.RegisterSearchProvider(&errorProvider{})
	_, err := runSearchQueries(context.Background(), []string{"a", "b", "c"}, rt, 4)
	if err == nil {
		t.Fatalf("expected error from failing provider")
	}
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
}

// fakeProvider is a test-only provider returning a fixed source set.
type fakeProvider struct {
	id         string
	maxResults int
	sources    []web.WebSearchSource
}

func (f *fakeProvider) ID() string      { return f.id }
func (f *fakeProvider) Available() bool { return true }
func (f *fakeProvider) Search(ctx context.Context, req web.WebSearchRequest) (web.WebSearchResult, error) {
	if req.MaxResults != nil && *req.MaxResults < len(f.sources) {
		return web.WebSearchResult{Sources: f.sources[:*req.MaxResults]}, nil
	}
	return web.WebSearchResult{Sources: f.sources}, nil
}

// errorProvider always errors.
type errorProvider struct{}

func (e *errorProvider) ID() string      { return "err" }
func (e *errorProvider) Available() bool { return true }
func (e *errorProvider) Search(ctx context.Context, req web.WebSearchRequest) (web.WebSearchResult, error) {
	return web.WebSearchResult{}, errBoom
}

var errBoom = errors.New("provider boom")

// TestBuildSearchParametersSchema_InterpolatesMaxQueries is the
// regression lock for the model-visible schema: the literal placeholder
// "maxQueries" must not appear in the queries.description string the
// model reads. Before the fix, the schema was unmarshalled once at package
// init with the placeholder "maxQueries (deployment policy)" left in
// place, so the model could only guess the cap and routinely overshot it,
// triggering the "queries must contain at most 4 queries" runtime error.
func TestBuildSearchParametersSchema_InterpolatesMaxQueries(t *testing.T) {
	const want = 4
	v, err := buildSearchParametersSchema(want)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("schema is not an object: %T", v)
	}
	props, ok := obj["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties is not an object: %T", obj["properties"])
	}
	queries, ok := props["queries"].(map[string]any)
	if !ok {
		t.Fatalf("queries is not an object: %T", props["queries"])
	}
	desc, _ := queries["description"].(string)
	if strings.Contains(desc, "maxQueries") {
		t.Fatalf("schema description still carries the maxQueries placeholder: %q", desc)
	}
	if !strings.Contains(desc, "1 to 4 queries") {
		t.Fatalf("schema description must carry the resolved cap (1 to 4 queries): %q", desc)
	}
}

// TestSearchDescriptionTemplate_InterpolatesMaxQueries is the
// regression lock for the model-visible description (the tool's top-level
// `description` field): the literal "maxQueries" placeholder must not
// survive fmt.Sprintf.
func TestSearchDescriptionTemplate_InterpolatesMaxQueries(t *testing.T) {
	out := fmt.Sprintf(searchDescriptionTemplate, 4)
	if strings.Contains(out, "maxQueries") {
		t.Fatalf("description still carries the maxQueries placeholder: %q", out)
	}
	if !strings.Contains(out, "1 to 4 queries") {
		t.Fatalf("description must carry the resolved cap (1 to 4 queries): %q", out)
	}
}

// TestSearchPromptSectionTemplate_InterpolatesMaxQueries is the
// regression lock for the system-prompt guidance: the literal "maxQueries"
// placeholder must not survive fmt.Sprintf.
func TestSearchPromptSectionTemplate_InterpolatesMaxQueries(t *testing.T) {
	out := fmt.Sprintf(searchPromptSectionTemplate, 4)
	if strings.Contains(out, "maxQueries") {
		t.Fatalf("prompt section still carries the maxQueries placeholder: %q", out)
	}
	if !strings.Contains(out, "1 to 4 queries") {
		t.Fatalf("prompt section must carry the resolved cap (1 to 4 queries): %q", out)
	}
}
