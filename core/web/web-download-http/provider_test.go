package downloadhttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"go-harness/core/web"
)

// The download provider's end-to-end wire path is exercised in the
// tool-web layer (download_test.go) using a stub WebDownloadProvider.
// This file focuses on the provider's lower-level mechanics that do
// not require a real network roundtrip — the streaming loop, the size
// cap, the cancel path, and the file cleanup.

func TestStreamToFile_HappyPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	src := bytes.NewReader([]byte("hello world"))
	written, truncated, err := newProviderForTest().streamToFile(context.Background(), src, f, 1024)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if truncated {
		t.Errorf("unexpected truncated=true")
	}
	if written != int64(len("hello world")) {
		t.Errorf("written = %d, want %d", written, len("hello world"))
	}
	if err = f.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "hello world" {
		t.Errorf("file content = %q, want %q", got, "hello world")
	}
}

func TestStreamToFile_TruncatesAtCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	// 1000-byte source, cap at 100: expect written=100, truncated=true.
	src := bytes.NewReader(bytes.Repeat([]byte("x"), 1000))
	written, truncated, err := newProviderForTest().streamToFile(context.Background(), src, f, 100)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if !truncated {
		t.Errorf("expected truncated=true")
	}
	if written != 100 {
		t.Errorf("written = %d, want 100", written)
	}
}

func TestStreamToFile_ZeroCapErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	_, _, err = newProviderForTest().streamToFile(context.Background(), bytes.NewReader([]byte("x")), f, 0)
	if err == nil {
		t.Fatal("expected error for zero cap")
	}
	var we *web.WebError
	if !errors.As(err, &we) || we.Code != web.CodeDownloadTooLarge {
		t.Errorf("expected WEB_DOWNLOAD_TOO_LARGE, got %v", err)
	}
}

func TestStreamToFile_CancellationCleansUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before any read
	_, _, err = newProviderForTest().streamToFile(ctx, &neverEndingReader{}, f, 1024)
	if err == nil {
		t.Fatal("expected error on canceled ctx") //nolint:misspell
	}
	var we *web.WebError
	if !errors.As(err, &we) || we.Code != web.CodeDownloadAborted {
		t.Errorf("expected WEB_DOWNLOAD_ABORTED, got %v", err)
	}
}

func TestWriteBody_CleansUpOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.bin")
	// Cancel ctx so streamToFile returns WEB_DOWNLOAD_ABORTED before
	// any bytes flow; writeBody must then remove the partial file.
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/octet-stream"}},
		Body:       io.NopCloser(bytes.NewReader([]byte("data"))),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider := newProviderForTest()
	u, _ := url.Parse("http://example.com/x")
	_, err := provider.writeBody(ctx, resp, u, web.WebDownloadRequest{
		URL:      "http://example.com/x",
		FilePath: path,
		MaxBytes: 1024,
	})
	if err == nil {
		t.Fatal("expected error on canceled ctx")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("expected file removed on error, stat err = %v", statErr)
	}
}

func TestIsRedirectStatus(t *testing.T) {
	cases := []struct {
		status int
		want   bool
	}{
		{301, true}, {302, true}, {303, true}, {307, true}, {308, true},
		{200, false}, {204, false}, {304, false}, {404, false}, {500, false},
	}
	for _, c := range cases {
		if got := isRedirectStatus(c.status); got != c.want {
			t.Errorf("isRedirectStatus(%d) = %v, want %v", c.status, got, c.want)
		}
	}
}

func TestResolveRedirect_Relative(t *testing.T) {
	base, _ := url.Parse("http://example.com/a/b")
	got, err := resolveRedirect("c", base)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.String() != "http://example.com/a/c" {
		t.Errorf("got %q, want %q", got, "http://example.com/a/c")
	}
}

func TestResolveRedirect_Absolute(t *testing.T) {
	base, _ := url.Parse("http://example.com/a")
	got, err := resolveRedirect("https://other.example/x", base)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.String() != "https://other.example/x" {
		t.Errorf("got %q", got)
	}
}

func TestDefaults(t *testing.T) {
	d := Defaults()
	if d.MaxBytes != 100*1024*1024 {
		t.Errorf("MaxBytes = %d, want 100 MiB", d.MaxBytes)
	}
	if d.TimeoutMs != 60_000 {
		t.Errorf("TimeoutMs = %d, want 60000", d.TimeoutMs)
	}
	if d.UserAgent == "" {
		t.Errorf("UserAgent should be non-empty")
	}
}

// newProviderForTest returns a provider with relaxed defaults suitable
// for tests. Timeouts are short so a misbehaving test does not hang.
func newProviderForTest() *HttpDownloadProvider {
	return NewHttpDownloadProvider(Limits{
		MaxResponseBytes: 10 * 1024 * 1024,
		MaxBytes:         10 * 1024 * 1024,
		TimeoutMs:        5000,
		MaxRedirects:     3,
		UserAgent:        "go-harness/test",
	})
}

// neverEndingReader returns zero bytes; the per-chunk ctx check in
// streamToFile is what short-circuits it.
type neverEndingReader struct{}

func (*neverEndingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}
