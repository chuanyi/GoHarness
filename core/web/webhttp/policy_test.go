package webhttp

import (
	"net"
	"net/url"
	"strings"
	"testing"

	"go-harness/core/web"
)

func TestValidateFetchUrl_AcceptsHttps(t *testing.T) {
	u, err := ValidateFetchUrl("https://example.com/path?q=1")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if u.Scheme != "https" || u.Host != "example.com" {
		t.Fatalf("unexpected URL: %+v", u)
	}
}

func TestValidateFetchUrl_RejectsFtp(t *testing.T) {
	_, err := ValidateFetchUrl("ftp://example.com/file")
	if err == nil {
		t.Fatalf("expected error for ftp scheme")
	}
	var we *web.WebError
	if !errAs(err, &we) || we.Code != web.CodeInvalidURL {
		t.Fatalf("expected WEB_INVALIDURL, got %v", err)
	}
}

func TestValidateFetchUrl_RejectsEmbeddedCredentials(t *testing.T) {
	_, err := ValidateFetchUrl("https://user:pass@example.com/path")
	if err == nil {
		t.Fatalf("expected error for embedded credentials")
	}
	var we *web.WebError
	if !errAs(err, &we) || we.Code != web.CodeBlockedURL {
		t.Fatalf("expected WEB_BLOCKEDURL, got %v", err)
	}
}

func TestValidateFetchUrl_RejectsOverlong(t *testing.T) {
	long := strings.Repeat("a", MaxRequestURLLength+1)
	urlStr := "https://example.com/" + long
	_, err := ValidateFetchUrl(urlStr)
	if err == nil {
		t.Fatalf("expected error for overlong URL")
	}
	var we *web.WebError
	if !errAs(err, &we) || we.Code != web.CodeInvalidURL {
		t.Fatalf("expected WEB_INVALIDURL, got %v", err)
	}
}

func TestValidateFetchUrl_AcceptsAtBoundary(t *testing.T) {
	long := strings.Repeat("a", MaxRequestURLLength-len("https://example.com/"))
	_, err := ValidateFetchUrl("https://example.com/" + long)
	if err != nil {
		t.Fatalf("URL at length boundary should be accepted: %v", err)
	}
}

func TestClassifyContentType(t *testing.T) {
	cases := []struct {
		ct   string
		want string
	}{
		{"text/html", web.BodyKindHTML},
		{"application/xhtml+xml", web.BodyKindHTML},
		{"text/html; charset=utf-8", web.BodyKindHTML},
		{"text/plain", web.BodyKindText},
		{"application/json", web.BodyKindText},
		{"application/xml", web.BodyKindText},
		{"application/ld+json", web.BodyKindText},
		{"image/png", ""},
		{"application/octet-stream", ""},
		{"", ""},
	}
	for _, c := range cases {
		got := ClassifyContentType(c.ct)
		if got != c.want {
			t.Errorf("ClassifyContentType(%q) = %q, want %q", c.ct, got, c.want)
		}
	}
}

func TestParseCharset(t *testing.T) {
	cases := []struct {
		ct   string
		want string
	}{
		{"text/html; charset=utf-8", "utf-8"},
		{"text/html; charset=ISO-8859-1", "iso-8859-1"},
		{"text/html; charset=\"UTF-8\"", "utf-8"},
		{"text/html", ""},
		{"application/json", ""},
	}
	for _, c := range cases {
		got := ParseCharset(c.ct)
		if got != c.want {
			t.Errorf("ParseCharset(%q) = %q, want %q", c.ct, got, c.want)
		}
	}
}

func TestDefaultPort(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://example.com/", "443"},
		{"http://example.com/", "80"},
		{"https://example.com:8443/x", "8443"},
		{"http://example.com:8080/x", "8080"},
		{"https://user:pass@example.com/", "443"},
	}
	for _, c := range cases {
		u, err := url.Parse(c.raw)
		if err != nil {
			t.Fatalf("parse %q: %v", c.raw, err)
		}
		if got := DefaultPort(u); got != c.want {
			t.Errorf("DefaultPort(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestIsSameOrigin(t *testing.T) {
	must := func(s string) *url.URL {
		u, err := ParseFetchUrl(s)
		if err != nil {
			t.Fatalf("must parse %s: %v", s, err)
		}
		return u
	}
	a := must("https://example.com/a")
	b := must("https://example.com/b")
	c := must("https://other.com/x")
	d := must("http://example.com/x")
	if !IsSameOrigin(a, b) {
		t.Errorf("same scheme+host should be same origin")
	}
	if IsSameOrigin(a, c) {
		t.Errorf("different host should NOT be same origin")
	}
	if IsSameOrigin(a, d) {
		t.Errorf("different scheme should NOT be same origin")
	}
}

func TestIsBlockedIP(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"127.255.255.254", true},
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"169.254.169.254", true},
		{"0.0.0.0", true},
		{"::1", true},
		{"fc00::1", true},
		{"fe80::1", true},
		{"ff02::1", true},
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"2001:4860:4860::8888", false},
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Errorf("parseIP(%q) failed", c.ip)
			continue
		}
		got := IsBlockedIP(ip)
		if got != c.blocked {
			t.Errorf("IsBlockedIP(%s) = %v, want %v", c.ip, got, c.blocked)
		}
	}
}

func TestHostnameIsBlocked(t *testing.T) {
	cases := []struct {
		host    string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"[::1]", true},
		{"localhost", false}, // not a literal IP; DNS resolver handles it
		{"example.com", false},
		{"8.8.8.8", false},
	}
	for _, c := range cases {
		got := HostnameIsBlocked(c.host)
		if got != c.blocked {
			t.Errorf("HostnameIsBlocked(%q) = %v, want %v", c.host, got, c.blocked)
		}
	}
}

// errAs is a minimal errors.As that doesn't require the test file to
// import errors. Keeps the imports tidy when this is the only error
// utility needed.
func errAs(err error, target **web.WebError) bool {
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
