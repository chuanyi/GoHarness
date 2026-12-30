package toolweb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-harness/core/fs"
	"go-harness/core/tools"
	"go-harness/core/web"
	"go-harness/util/losslessjson"
)

// stubDownloadProvider is the test counterpart to stubProvider for
// downloads. It returns a fixed WebDownloadResult without touching the
// network so the tool-layer parse/canonical/render pipeline can be
// tested offline.
type stubDownloadProvider struct {
	id     string
	result web.WebDownloadResult
	err    error
}

func (p *stubDownloadProvider) ID() string      { return p.id }
func (p *stubDownloadProvider) Available() bool { return true }
func (p *stubDownloadProvider) Download(_ context.Context, _ web.WebDownloadRequest) (web.WebDownloadResult, error) {
	return p.result, p.err
}

func newRuntimeWithDownloadStub(t *testing.T, p *stubDownloadProvider) (*web.WebRuntime, func()) {
	t.Helper()
	rt, err := web.NewWebRuntime(web.RuntimeConfig{})
	if err != nil {
		t.Fatalf("NewWebRuntime: %v", err)
	}
	disposer := rt.RegisterDownloadProvider(p)
	return rt, disposer
}

func parseDownloadArgsValue(t *testing.T, m map[string]any) losslessjson.Value {
	t.Helper()
	return m
}

// ---------------- parseDownloadArgs ----------------

func TestParseDownloadArgs_RequiresURL(t *testing.T) {
	if _, err := parseDownloadArgs(parseDownloadArgsValue(t, map[string]any{
		"file_path": "downloads/x.zip",
	}), 60); err == nil {
		t.Fatal("expected error when url missing")
	}
}

func TestParseDownloadArgs_RequiresFilePath(t *testing.T) {
	if _, err := parseDownloadArgs(parseDownloadArgsValue(t, map[string]any{
		"url": "https://example.com/x",
	}), 60); err == nil {
		t.Fatal("expected error when file_path missing")
	}
}

func TestParseDownloadArgs_EmptyFields(t *testing.T) {
	cases := []struct {
		name string
		m    map[string]any
	}{
		{"empty url", map[string]any{"url": "", "file_path": "x"}},
		{"empty file_path", map[string]any{"url": "https://example.com", "file_path": ""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseDownloadArgs(parseDownloadArgsValue(t, c.m), 60); err == nil {
				t.Fatalf("expected error for %s", c.name)
			}
		})
	}
}

func TestParseDownloadArgs_BadScheme(t *testing.T) {
	if _, err := parseDownloadArgs(parseDownloadArgsValue(t, map[string]any{
		"url":       "ftp://example.com/x",
		"file_path": "x",
	}), 60); err == nil {
		t.Fatal("expected error for non-http scheme")
	}
}

func TestParseDownloadArgs_TimeoutDefaults(t *testing.T) {
	da, err := parseDownloadArgs(parseDownloadArgsValue(t, map[string]any{
		"url":       "https://example.com/x",
		"file_path": "x",
	}), 60)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if da.Timeout != 60 {
		t.Errorf("default timeout = %d, want 60", da.Timeout)
	}
}

func TestParseDownloadArgs_TimeoutClampsToMax(t *testing.T) {
	da, err := parseDownloadArgs(parseDownloadArgsValue(t, map[string]any{
		"url":       "https://example.com/x",
		"file_path": "x",
		"timeout":   float64(99999),
	}), 60)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if da.Timeout != 600 {
		t.Errorf("timeout clamp = %d, want 600", da.Timeout)
	}
}

func TestParseDownloadArgs_TimeoutRejectsNonInt(t *testing.T) {
	if _, err := parseDownloadArgs(parseDownloadArgsValue(t, map[string]any{
		"url":       "https://example.com/x",
		"file_path": "x",
		"timeout":   "soon",
	}), 60); err == nil {
		t.Fatal("expected error for non-integer timeout")
	}
}

// ---------------- canonicalizeDownloadResult ----------------

func TestCanonicalizeDownloadResult(t *testing.T) {
	r := web.WebDownloadResult{
		URL:          "https://example.com/x",
		StatusCode:   200,
		ContentType:  "application/zip",
		BytesWritten: 1234,
		Truncated:    false,
	}
	v := canonicalizeDownloadResult(r, "/workspace/downloads/x.zip")
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("value type = %T", v)
	}
	if m["filePath"] != "/workspace/downloads/x.zip" {
		t.Errorf("filePath = %v", m["filePath"])
	}
	if m["bytesWritten"] != int64(1234) {
		t.Errorf("bytesWritten = %v", m["bytesWritten"])
	}
	if m["contentType"] != "application/zip" {
		t.Errorf("contentType = %v", m["contentType"])
	}
}

// ---------------- renderDownloadResult ----------------

func TestRenderDownloadResult_IncludesAllFields(t *testing.T) {
	value := map[string]any{
		"url":          "https://example.com/x",
		"statusCode":   200,
		"filePath":     "/workspace/downloads/x.zip",
		"bytesWritten": int64(4096),
		"contentType":  "application/zip",
		"truncated":    false,
	}
	blocks, err := renderDownloadResult(nil, value)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	text := blocks[0].Text
	for _, expect := range []string{
		"Downloaded 4096 bytes",
		"https://example.com/x",
		"HTTP 200",
		"/workspace/downloads/x.zip",
		"application/zip",
		ExternalWebContentNotice,
	} {
		if !strings.Contains(text, expect) {
			t.Errorf("rendered text missing %q: %q", expect, text)
		}
	}
}

func TestRenderDownloadResult_TruncatedNotice(t *testing.T) {
	value := map[string]any{
		"url":          "https://example.com/x",
		"statusCode":   200,
		"filePath":     "/workspace/x",
		"bytesWritten": int64(100),
		"contentType":  "application/octet-stream",
		"truncated":    true,
	}
	blocks, err := renderDownloadResult(nil, value)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	text := blocks[0].Text
	if !strings.Contains(text, "truncated") {
		t.Errorf("truncation notice missing: %q", text)
	}
}

// ---------------- end-to-end via stub provider ----------------

// TestEndToEndViaStub wires a stub download provider into the seam
// and runs the full executor path. Confirms the canonical value
// carries the resolved absolute path (not the user-supplied relative).
func TestDownloadEndToEndViaStub(t *testing.T) {
	workspace := t.TempDir()
	fsLocal := fs.NewLocal(workspace)

	stub := &stubDownloadProvider{
		id: "stub",
		result: web.WebDownloadResult{
			URL:          "https://example.com/x",
			StatusCode:   200,
			ContentType:  "application/zip",
			BytesWritten: 4096,
			Truncated:    false,
		},
	}
	rt, dispose := newRuntimeWithDownloadStub(t, stub)
	defer dispose()

	args := parseDownloadArgsValue(t, map[string]any{
		"url":       "https://example.com/x",
		"file_path": "downloads/x.zip",
	})
	cfg := Config{
		DownloadTimeoutMs: DefaultDownloadTimeoutMs,
		DownloadMaxBytes:  DefaultDownloadMaxBytes,
	}
	executor := makeDownloadExecutor(rt, fsLocal, cfg)
	value, err := executor(context.Background(), args, tools.RunContext{})
	if err != nil {
		t.Fatalf("executor: %v", err)
	}
	m, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value type = %T", value)
	}
	gotPath, _ := m["filePath"].(string)
	wantPath := filepath.Join(workspace, "downloads", "x.zip")
	if gotPath != wantPath {
		t.Errorf("canonical filePath = %q, want %q", gotPath, wantPath)
	}

	blocks, err := renderDownloadResult(args, value)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	text := blocks[0].Text
	if !strings.Contains(text, wantPath) {
		t.Errorf("rendered text missing resolved path: %q", text)
	}
}

// TestEndToEndRejectsPathOutsideWorkspace ensures the executor refuses
// paths that escape the session workspace. Mirrors write's escape
// guard so web_download cannot plant files outside the user's sandbox.
func TestEndToEndRejectsPathOutsideWorkspace(t *testing.T) {
	workspace := t.TempDir()
	fsLocal := fs.NewLocal(workspace)
	stub := &stubDownloadProvider{id: "stub"}
	rt, dispose := newRuntimeWithDownloadStub(t, stub)
	defer dispose()

	args := parseDownloadArgsValue(t, map[string]any{
		"url":       "https://example.com/x",
		"file_path": "../outside.bin",
	})
	cfg := Config{DownloadTimeoutMs: DefaultDownloadTimeoutMs, DownloadMaxBytes: DefaultDownloadMaxBytes}
	executor := makeDownloadExecutor(rt, fsLocal, cfg)
	_, err := executor(context.Background(), args, tools.RunContext{})
	if err == nil {
		t.Fatal("expected error for path outside workspace")
	}
	var we *web.WebError
	if !asWebError(err, &we) || we.Code != web.CodeInvalidFilePath {
		t.Errorf("expected WEB_INVALID_FILE_PATH, got %v", err)
	}
}

// TestEndToEndRealHTTP exercises the full pipeline against a local
// httptest server. The download provider blocks loopback literals so
// the real test path runs through the stub provider (see
// TestEndToEndViaStub); this test is kept as a placeholder for future
// transport-injection work.
func TestDownloadEndToEndRealHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("binary"))
	}))
	defer srv.Close()
	_ = srv.URL
	_ = os.Stat // keep import alive for future write-verification
	t.Skip("loopback is blocked by the SSRF guard; covered by TestEndToEndViaStub")
}

// asWebError is a small errors.As helper local to this test file so
// the existing losslessjson/errAs pattern from fetch_test does not
// pollute the test package surface.
func asWebError(err error, target **web.WebError) bool {
	for err != nil {
		if we, ok := err.(*web.WebError); ok {
			*target = we
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
