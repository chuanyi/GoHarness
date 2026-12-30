package toolweb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-harness/core/tools"
	"go-harness/core/web"
	"go-harness/util/losslessjson"
)

// stubProvider implements web.WebFetchProvider by returning a fixed
// WebFetchResult. Used so the parse/canonical/render pipeline can be
// tested offline — the format conversion does not depend on the wire
// at all.
type stubProvider struct {
	id     string
	result web.WebFetchResult
}

func (p *stubProvider) ID() string      { return p.id }
func (p *stubProvider) Available() bool { return true }
func (p *stubProvider) Fetch(_ context.Context, _ web.WebFetchRequest) (web.WebFetchResult, error) {
	return p.result, nil
}

func newRuntimeWithStub(t *testing.T, result web.WebFetchResult) (*web.WebRuntime, func()) {
	t.Helper()
	rt, err := web.NewWebRuntime(web.RuntimeConfig{})
	if err != nil {
		t.Fatalf("NewWebRuntime: %v", err)
	}
	disposer := rt.RegisterFetchProvider(&stubProvider{id: "stub", result: result})
	return rt, disposer
}

func parseArgsValue(t *testing.T, m map[string]any) losslessjson.Value {
	t.Helper()
	return m
}

// htmlFixture is the body used by the format tests. It contains a
// script tag (must be stripped), nested block elements, and a multi-
// line paragraph so whitespace normalization can be observed.
const htmlFixture = `<html><head><title>T</title><script>alert(1)</script></head>` +
	`<body><h1>Hello</h1><p>body</p><p>multi   line   text</p></body></html>`

// ---------------- parseFetchArgs ----------------

func TestParseFetchArgs_AcceptsHttps(t *testing.T) {
	args := parseArgsValue(t, map[string]any{"url": "https://example.com/x"})
	fa, err := parseFetchArgs(args, DefaultFetchFormat)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if fa.URL != "https://example.com/x" {
		t.Errorf("URL = %q", fa.URL)
	}
	if fa.Format != DefaultFetchFormat {
		t.Errorf("Format default = %q, want %q", fa.Format, DefaultFetchFormat)
	}
}

func TestParseFetchArgs_EmptyURL(t *testing.T) {
	args := parseArgsValue(t, map[string]any{"url": ""})
	if _, err := parseFetchArgs(args, DefaultFetchFormat); err == nil {
		t.Fatal("expected error for empty url")
	}
}

func TestParseFetchArgs_BadScheme(t *testing.T) {
	args := parseArgsValue(t, map[string]any{"url": "ftp://example.com"})
	if _, err := parseFetchArgs(args, DefaultFetchFormat); err == nil {
		t.Fatal("expected error for non-http scheme")
	}
}

func TestParseFetchArgs_FormatEnum(t *testing.T) {
	cases := []struct {
		format string
		want   string
	}{
		{FetchFormatText, FetchFormatText},
		{FetchFormatMarkdown, FetchFormatMarkdown},
		{FetchFormatHTML, FetchFormatHTML},
	}
	for _, c := range cases {
		args := parseArgsValue(t, map[string]any{"url": "https://example.com", "format": c.format})
		fa, err := parseFetchArgs(args, DefaultFetchFormat)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if fa.Format != c.want {
			t.Errorf("Format = %q, want %q", fa.Format, c.want)
		}
	}
}

func TestParseFetchArgs_FormatInvalid(t *testing.T) {
	args := parseArgsValue(t, map[string]any{"url": "https://example.com", "format": "xml"})
	if _, err := parseFetchArgs(args, DefaultFetchFormat); err == nil {
		t.Fatal("expected error for invalid format")
	}
}

func TestParseFetchArgs_FormatEmptyFallsBack(t *testing.T) {
	args := parseArgsValue(t, map[string]any{"url": "https://example.com", "format": ""})
	fa, err := parseFetchArgs(args, FetchFormatText)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if fa.Format != FetchFormatText {
		t.Errorf("empty format should fall back to default, got %q", fa.Format)
	}
}

// ---------------- canonicalizeFetchResult ----------------

func TestCanonicalizeFetchResult_FormatField(t *testing.T) {
	result := web.WebFetchResult{
		URL:        "https://example.com/",
		StatusCode: 200,
		Body:       web.WebFetchBody{Kind: web.BodyKindHTML, Content: "<h1>Hi</h1>"},
		Truncated:  false,
	}
	fa := fetchArgs{URL: "https://example.com/", Format: FetchFormatMarkdown}
	v := canonicalizeFetchResult(result, fa, 0)
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("canonicalize returned %T", v)
	}
	if m["format"] != FetchFormatMarkdown {
		t.Errorf("canonical format = %v, want %q", m["format"], FetchFormatMarkdown)
	}
}

func TestCanonicalizeFetchResult_TruncationCap(t *testing.T) {
	result := web.WebFetchResult{
		URL:        "https://example.com/",
		StatusCode: 200,
		Body:       web.WebFetchBody{Kind: web.BodyKindHTML, Content: strings.Repeat("x", 1000)},
		Truncated:  false,
	}
	fa := fetchArgs{Format: FetchFormatHTML}
	v := canonicalizeFetchResult(result, fa, 100)
	m := v.(map[string]any)
	body := m["body"].(map[string]any)
	if len(body["content"].(string)) != 100 {
		t.Errorf("content length = %d, want 100", len(body["content"].(string)))
	}
	if m["truncated"] != true {
		t.Errorf("truncated flag should be true after cap")
	}
}

// ---------------- convertFetchBody ----------------

func TestConvertFetchBody_HTMLToText(t *testing.T) {
	got, notice, err := convertFetchBody(web.BodyKindHTML, FetchFormatText, htmlFixture)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if notice == "" {
		t.Errorf("expected conversion notice")
	}
	if strings.Contains(got, "alert(1)") {
		t.Errorf("script content leaked: %q", got)
	}
	if !strings.Contains(got, "Hello") {
		t.Errorf("missing 'Hello': %q", got)
	}
	if !strings.Contains(got, "body") {
		t.Errorf("missing 'body': %q", got)
	}
	if !strings.Contains(got, "multi line text") {
		t.Errorf("whitespace not normalized: %q", got)
	}
	if strings.Contains(got, "multi   line   text") {
		t.Errorf("whitespace not collapsed: %q", got)
	}
}

func TestConvertFetchBody_HTMLToMarkdown(t *testing.T) {
	got, notice, err := convertFetchBody(web.BodyKindHTML, FetchFormatMarkdown, htmlFixture)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if notice == "" {
		t.Errorf("expected conversion notice")
	}
	if !strings.Contains(got, "# Hello") {
		t.Errorf("markdown missing h1 heading: %q", got)
	}
	if !strings.Contains(got, "body") {
		t.Errorf("markdown missing p content: %q", got)
	}
	if strings.Contains(got, "alert(1)") {
		t.Errorf("markdown leaked script content: %q", got)
	}
}

func TestConvertFetchBody_HTMLPassthrough(t *testing.T) {
	got, notice, err := convertFetchBody(web.BodyKindHTML, FetchFormatHTML, htmlFixture)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if notice != "" {
		t.Errorf("unexpected notice for passthrough: %q", notice)
	}
	if !strings.Contains(got, "<h1>") {
		t.Errorf("HTML passthrough lost tags: %q", got)
	}
	if !strings.Contains(got, "<script>") {
		t.Errorf("HTML passthrough lost script tag: %q", got)
	}
}

func TestConvertFetchBody_TextPassthrough(t *testing.T) {
	const body = "plain text body\nwith newlines"
	got, _, err := convertFetchBody(web.BodyKindText, FetchFormatMarkdown, body)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got != body {
		t.Errorf("text passthrough modified body: got %q want %q", got, body)
	}
}

func TestConvertFetchBody_UnknownFormatFallsBackToHTML(t *testing.T) {
	got, notice, err := convertFetchBody(web.BodyKindHTML, "bogus", htmlFixture)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if notice == "" {
		t.Errorf("expected notice for unknown format")
	}
	if !strings.Contains(got, "<h1>") {
		t.Errorf("unknown format should fall back to raw HTML, got %q", got)
	}
}

// ---------------- renderFetchResult ----------------

func TestRenderFetchResult_FormatMarkdown(t *testing.T) {
	value := map[string]any{
		"url":        "https://example.com/",
		"statusCode": 200,
		"format":     FetchFormatMarkdown,
		"body":       map[string]any{"kind": web.BodyKindHTML, "content": htmlFixture},
		"truncated":  false,
	}
	blocks, err := renderFetchResult(nil, value)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}
	text := blocks[0].Text
	if !strings.Contains(text, "# Hello") {
		t.Errorf("markdown header missing: %q", text)
	}
	if !strings.Contains(text, ExternalWebContentNotice) {
		t.Errorf("notice missing: %q", text)
	}
}

func TestRenderFetchResult_TruncatedNotice(t *testing.T) {
	value := map[string]any{
		"url":        "https://example.com/",
		"statusCode": 200,
		"format":     FetchFormatText,
		"body":       map[string]any{"kind": web.BodyKindHTML, "content": "<p>hi</p>"},
		"truncated":  true,
	}
	blocks, err := renderFetchResult(nil, value)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	text := blocks[0].Text
	if !strings.Contains(text, "truncated") {
		t.Errorf("truncation footer missing: %q", text)
	}
}

// ---------------- end-to-end via stub provider ----------------

// TestEndToEndViaStub wires a stub provider into the seam and runs the
// full executor path: parse → fetch (stubbed) → canonicalize → render.
// Confirms the format field flows from arguments through canonical value
// to the model-facing text without losing the requested format.
func TestFetchEndToEndViaStub(t *testing.T) {
	result := web.WebFetchResult{
		URL:        "https://example.com/",
		StatusCode: 200,
		Body:       web.WebFetchBody{Kind: web.BodyKindHTML, Content: htmlFixture},
	}
	rt, dispose := newRuntimeWithStub(t, result)
	defer dispose()

	args := parseArgsValue(t, map[string]any{
		"url":    "https://example.com/",
		"format": FetchFormatText,
	})
	cfg := Config{
		FetchTimeoutMs:      DefaultTimeoutMs,
		FetchMaxOutputChars: DefaultFetchMaxOutputChars,
		FetchFormat:         DefaultFetchFormat,
	}
	executor := makeFetchExecutor(rt, cfg)
	value, err := executor(context.Background(), args, tools.RunContext{})
	if err != nil {
		t.Fatalf("executor: %v", err)
	}
	m, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value type = %T", value)
	}
	if m["format"] != FetchFormatText {
		t.Errorf("canonical format = %v, want %q", m["format"], FetchFormatText)
	}

	blocks, err := renderFetchResult(args, value)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	text := blocks[0].Text
	if strings.Contains(text, "alert(1)") {
		t.Errorf("script content leaked into rendered text: %q", text)
	}
	if !strings.Contains(text, "Hello") {
		t.Errorf("rendered text missing 'Hello': %q", text)
	}
}

// TestEndToEndRealHTTP exercises the full pipeline against a local
// httptest server. The fetch provider blocks loopback literals so the
// real test path runs through the stub provider (see TestEndToEndViaStub);
// this test is kept as a placeholder for future transport-injection work.
func TestFetchEndToEndRealHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(htmlFixture))
	}))
	defer srv.Close()
	// Touch srv so the linter doesn't flag it as unused while the test is
	// skipped. Once a permissive transport is exposed, the test body
	// injects it and removes the Skip.
	_ = srv.URL
	t.Skip("loopback is blocked by the SSRF guard; covered by TestEndToEndViaStub")
}
