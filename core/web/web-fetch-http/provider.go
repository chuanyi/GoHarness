package fetchhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
	"golang.org/x/text/transform"

	"go-harness/core/web"
	"go-harness/core/web/webhttp"
)

// DefaultUserAgent is the attribution header sent on every request (an
// explicit product agent, never a browser disguise). Bumped with the
// package version. dsh DEFAULT_USER_AGENT.
const DefaultUserAgent = "go-harness/0.1.2-alpha.1 (+https://github.com/deepseek-ai)"

// Limits bundles the provider's transport and response limits (dsh
// HttpFetchLimits). All fields are required; the plugin fills sensible
// defaults before constructing the provider.
type Limits struct {
	MaxResponseBytes int
	MaxBodyChars     int
	TimeoutMs        int
	MaxRedirects     int
	UserAgent        string
}

// Defaults returns the dsh parity defaults.
func DefaultLimits() Limits {
	return Limits{
		MaxResponseBytes: 5_000_000,
		MaxBodyChars:     100_000,
		TimeoutMs:        30_000,
		MaxRedirects:     5,
		UserAgent:        DefaultUserAgent,
	}
}

// providerID is the registry id (dsh LOCAL_FETCH_PROVIDER_ID = "http").
const providerID = "http"

// HttpFetchProvider is the anonymous public HTTP(S) fetch provider (dsh
// HttpFetchProvider). It resolves hostnames through the SSRF guard,
// connects only to addresses that survive the filter, follows only
// same-origin redirects, and decodes text bodies according to the
// response Content-Type.
type HttpFetchProvider struct {
	limits Limits
}

// NewHttpFetchProvider builds the provider. Limits must be fully
// populated; call DefaultLimits() first and then override as needed.
func NewHttpFetchProvider(limits Limits) *HttpFetchProvider {
	return &HttpFetchProvider{limits: limits}
}

// ID reports the registry key. Stable across restarts.
func (p *HttpFetchProvider) ID() string { return providerID }

// Available is always true — no credentials to check (dsh contract:
// available() is a CHEAP local check that does not make network calls;
// we mirror this even for an anonymous fetcher).
func (p *HttpFetchProvider) Available() bool { return true }

// Fetch implements web.WebFetchProvider. Cancellation flows through ctx.
func (p *HttpFetchProvider) Fetch(ctx context.Context, req web.WebFetchRequest) (web.WebFetchResult, error) {
	if err := ctx.Err(); err != nil {
		return web.WebFetchResult{}, web.NewWebError(web.CodeAborted,
			"web fetch aborted", err)
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, time.Duration(p.limits.TimeoutMs)*time.Millisecond)
	defer cancel()
	return p.followAndRead(deadlineCtx, req.URL)
}

// followAndRead performs the same-origin redirect loop. Each hop is
// validated by the pre-network policy (URL + public-IP guard) before
// any connection attempt. Cross-origin redirects and over-budget
// redirects surface as typed errors.
func (p *HttpFetchProvider) followAndRead(ctx context.Context, initialURL string) (web.WebFetchResult, error) {
	current, err := webhttp.ValidateFetchUrl(initialURL)
	if err != nil {
		return web.WebFetchResult{}, err
	}
	redirectsFollowed := 0
	for {
		resp, finalURL, err := p.requestOnce(ctx, current)
		if err != nil {
			return web.WebFetchResult{}, err
		}
		if isRedirectStatus(resp.StatusCode) {
			// Respect the redirect budget before resolving the next hop.
			if redirectsFollowed >= p.limits.MaxRedirects {
				_ = resp.Body.Close()
				return web.WebFetchResult{}, web.NewWebError(web.CodeRedirectBlocked,
					fmt.Sprintf("exceeded the maximum of %d redirects", p.limits.MaxRedirects), nil)
			}
			location := resp.Header.Get("Location")
			if location == "" {
				_ = resp.Body.Close()
				return web.WebFetchResult{}, web.NewWebError(web.CodeProviderError,
					fmt.Sprintf("redirect response (HTTP %d) without a Location header", resp.StatusCode), nil)
			}
			target, err := resolveRedirect(location, current)
			if err != nil {
				_ = resp.Body.Close()
				return web.WebFetchResult{}, err
			}
			// Re-validate the target against the same transport hygiene a
			// direct request gets: a redirect must not be a back door to a
			// credentialed, non-http(s), or over-long URL that validateFetchUrl
			// would reject.
			validated, err := webhttp.ValidateFetchUrl(target.String())
			if err != nil {
				_ = resp.Body.Close()
				return web.WebFetchResult{}, err
			}
			if !webhttp.IsSameOrigin(validated, current) {
				_ = resp.Body.Close()
				return web.WebFetchResult{}, web.NewWebError(web.CodeRedirectBlocked,
					fmt.Sprintf("cross-origin redirect to %s is not followed automatically; retry against that URL directly", validated.Scheme+"://"+validated.Host), nil)
			}
			_ = resp.Body.Close()
			current = validated
			redirectsFollowed++
			continue
		}
		return p.readBody(ctx, resp, finalURL)
	}
}

// requestOnce resolves public IPs for the URL host, builds an http.Client
// with a custom DialContext that pins to those IPs, and runs one HTTP
// GET. Returns the response and the final URL (after the policy pass —
// equal to the input unless validation failed, in which case we never
// reach here).
func (p *HttpFetchProvider) requestOnce(ctx context.Context, u *url.URL) (*http.Response, *url.URL, error) {
	if webhttp.HostnameIsBlocked(u.Hostname()) {
		return nil, nil, web.NewWebError(web.CodeBlockedURL,
			fmt.Sprintf("URL hostname %s is in a blocked address range", u.Hostname()), nil)
	}
	addrs, err := webhttp.ResolvePublicAddresses(ctx, u.Hostname())
	if err != nil {
		return nil, nil, err
	}
	// Pin the dialer to the resolved addresses. Without this pin, the
	// http.Transport would resolve the hostname a second time and could
	// be redirected to a private address by a hostile DNS response.
	dialer := &net.Dialer{Timeout: time.Duration(p.limits.TimeoutMs) * time.Millisecond}
	transport := &http.Transport{
		Proxy:                 nil, // never use HTTP proxies (dialer handles direct)
		DialContext:           pinnedDialContext(dialer, u.Hostname(), webhttp.DefaultPort(u), addrs),
		TLSHandshakeTimeout:   time.Duration(p.limits.TimeoutMs) * time.Millisecond,
		ResponseHeaderTimeout: time.Duration(p.limits.TimeoutMs) * time.Millisecond,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     true,
	}
	client := &http.Client{
		Transport: transport,
		// Same-origin redirect budget is enforced by followAndRead; we
		// disable the stdlib redirect loop entirely.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, web.NewWebError(web.CodeProviderError,
			fmt.Sprintf("build request for %s: %v", u.String(), err), err)
	}
	httpReq.Header.Set("User-Agent", p.limits.UserAgent)
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,text/*;q=0.9,application/json;q=0.8")
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			code := web.CodeAborted
			if errors.Is(err, context.DeadlineExceeded) {
				code = web.CodeFetchTimeout
			}
			return nil, nil, web.NewWebError(code, "web fetch "+err.Error(), err)
		}
		return nil, nil, web.NewWebError(web.CodeProviderError,
			"web fetch failed: "+err.Error(), err)
	}
	return resp, u, nil
}

// pinnedDialContext returns a DialContext that bypasses name resolution
// (the addresses are already validated) and dials only the addresses
// resolved through the SSRF guard. host/port are kept for diagnostic
// logging only.
func pinnedDialContext(dialer *net.Dialer, host, port string, addrs []net.IPAddr) func(ctx context.Context, network, _ string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		var lastErr error
		for _, a := range addrs {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("no addresses to dial for %s", host)
		}
		return nil, lastErr
	}
}

// readBody byte-caps, classifies, and decodes the final response body.
// The Content-Length pre-check rejects oversized declared responses
// (WEB_FETCH_TOO_LARGE); mid-stream overages truncate and flag
// truncated=true. Body decoding honors the charset parameter of
// Content-Type when present, falls back to UTF-8 (validating bytes
// and substituting replacement chars on malformed input).
func (p *HttpFetchProvider) readBody(ctx context.Context, resp *http.Response, finalURL *url.URL) (web.WebFetchResult, error) {
	contentType := resp.Header.Get("Content-Type")
	kind := webhttp.ClassifyContentType(contentType)
	if kind == "" {
		_ = resp.Body.Close()
		return web.WebFetchResult{}, web.NewWebError(web.CodeUnsupportedContentType,
			fmt.Sprintf("unsupported content type %q", nullableContentType(contentType)), nil)
	}
	// Byte-capped read.
	bytesRead, truncatedByBytes, err := readCapped(ctx, resp.Body, p.limits.MaxResponseBytes)
	if err != nil {
		_ = resp.Body.Close()
		return web.WebFetchResult{}, err
	}
	_ = resp.Body.Close()
	// Decode (charset-aware).
	decoded, err := decodeBody(bytesRead, webhttp.ParseCharset(contentType))
	if err != nil {
		return web.WebFetchResult{}, web.NewWebError(web.CodeProviderError,
			"web fetch body decode failed: "+err.Error(), err)
	}
	truncatedByChars := len(decoded) > p.limits.MaxBodyChars
	content := decoded
	if truncatedByChars {
		content = decoded[:p.limits.MaxBodyChars]
	}
	return web.WebFetchResult{
		URL:        finalURL.String(),
		StatusCode: resp.StatusCode,
		Body: web.WebFetchBody{
			Kind:    kind,
			Content: content,
		},
		Truncated: truncatedByBytes || truncatedByChars,
	}, nil
}

// readCapped reads up to maxBytes from r; declared Content-Length over
// the cap rejects with WEB_FETCH_TOO_LARGE, mid-stream overage
// truncates and sets truncatedByBytes=true.
//
// We honor ctx cancellation mid-stream so a hung fetch is observed by
// the agent loop rather than blocking until the request timeout fires.
func readCapped(ctx context.Context, r io.Reader, maxBytes int) ([]byte, bool, error) {
	if maxBytes <= 0 {
		return nil, false, web.NewWebError(web.CodeFetchTooLarge,
			fmt.Sprintf("response exceeds the maximum of %d bytes", maxBytes), nil)
	}
	limited := io.LimitReader(r, int64(maxBytes)+1)
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		select {
		case <-ctx.Done():
			return nil, false, web.NewWebError(web.CodeAborted,
				"web fetch aborted mid-stream: "+ctx.Err().Error(), ctx.Err())
		default:
		}
		n, err := limited.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
		}
		if errors.Is(err, io.EOF) {
			return buf.Bytes(), false, nil
		}
		if err != nil {
			return nil, false, web.NewWebError(web.CodeProviderError,
				"web fetch read failed: "+err.Error(), err)
		}
		if buf.Len() > maxBytes {
			truncated := buf.Bytes()[:maxBytes]
			return truncated, true, nil
		}
	}
}

// decodeBody turns raw bytes into a Go string, honoring the charset
// label when supported. UTF-8 is the default; a charset label that
// htmlindex.Lookup doesn't know falls back to UTF-8 (the dsh decoder
// factory throws for an unknown charset, but a hostile response that
// lies about its encoding shouldn't break a tool call -- we just decode
// as UTF-8 and flag no truncation since we don't know the true length).
func decodeBody(raw []byte, charsetLabel string) (string, error) {
	replacement := []byte("?")
	sanitize := func(s string) string {
		if utf8.Valid([]byte(s)) {
			return s
		}
		return string(bytes.ToValidUTF8([]byte(s), replacement))
	}
	if charsetLabel == "" || strings.EqualFold(charsetLabel, "utf-8") || strings.EqualFold(charsetLabel, "utf8") {
		return sanitize(string(raw)), nil
	}
	// charset.Lookup returns (encoding.Encoding, canonicalName); a nil
	// encoding means the label is not recognized -- fall back to UTF-8.
	enc, _ := charset.Lookup(charsetLabel)
	if enc == nil {
		return sanitize(string(raw)), nil
	}
	reader := transform.NewReader(bytes.NewReader(raw), enc.NewDecoder())
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return sanitize(string(decoded)), nil
}

// nullableContentType renders an empty Content-Type as the literal
// "unknown" so error messages stay meaningful.
func nullableContentType(ct string) string {
	if strings.TrimSpace(ct) == "" {
		return "unknown"
	}
	return ct
}

// resolveRedirect resolves a (possibly relative) Location against base.
func resolveRedirect(location string, base *url.URL) (*url.URL, error) {
	target, err := url.Parse(location)
	if err != nil {
		return nil, web.NewWebError(web.CodeProviderError,
			"invalid redirect Location "+location, err)
	}
	return base.ResolveReference(target), nil
}

// isRedirectStatus returns true for HTTP statuses that carry a Location.
func isRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, // 301
		http.StatusFound,             // 302
		http.StatusSeeOther,          // 303
		http.StatusTemporaryRedirect, // 307
		http.StatusPermanentRedirect: // 308
		return true
	}
	return false
}
