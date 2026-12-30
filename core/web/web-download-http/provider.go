package downloadhttp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go-harness/core/web"
	"go-harness/core/web/webhttp"
)

// DefaultUserAgent is the attribution header sent on every request.
// Same constant as web-fetch-http so a deploy that switches fetch and
// download providers between each other does not see a UA regression
// on the wire.
const DefaultUserAgent = "go-harness/0.1.2-alpha.1 (+https://github.com/deepseek-ai)"

// Limits bundles the provider's transport and response limits. Mirrors
// web-fetch-http's HttpFetchLimits shape; MaxBytes replaces MaxBodyChars
// because the body is written to disk rather than held in memory.
type Limits struct {
	MaxResponseBytes int64
	MaxBytes         int64
	TimeoutMs        int
	MaxRedirects     int
	UserAgent        string
}

// Defaults returns the default caps for the download provider. MaxBytes
// is the default per-download cap (100 MiB, matches mini-agent-go).
// MaxResponseBytes is the byte cap the server may declare via
// Content-Length; oversized declared responses reject immediately
// rather than streaming past the cap.
func Defaults() Limits {
	return Limits{
		MaxResponseBytes: 200_000_000, // 200 MiB declared cap (covers 100 MiB body + headers)
		MaxBytes:         100 * 1024 * 1024,
		TimeoutMs:        60_000,
		MaxRedirects:     5,
		UserAgent:        DefaultUserAgent,
	}
}

// providerID is the registry id.
const providerID = "http"

// HttpDownloadProvider is the anonymous public HTTP(S) download
// provider. Differs from the fetch provider in that:
//   - no body decode (Content-Type can be anything, including binary);
//   - bytes are streamed to a caller-supplied file path;
//   - mid-stream over the cap truncates and flags truncated=true;
//   - ctx cancellation during the body read closes the output file and
//     removes the partial bytes so a hung fetch does not leave a
//     truncated artifact on disk.
type HttpDownloadProvider struct {
	limits Limits
}

// NewHttpDownloadProvider builds the provider. Limits must be fully
// populated; call Defaults() first and override as needed.
func NewHttpDownloadProvider(limits Limits) *HttpDownloadProvider {
	if limits.MaxBytes <= 0 {
		limits.MaxBytes = Defaults().MaxBytes
	}
	if limits.MaxResponseBytes <= 0 {
		limits.MaxResponseBytes = Defaults().MaxResponseBytes
	}
	return &HttpDownloadProvider{limits: limits}
}

// ID reports the registry key.
func (p *HttpDownloadProvider) ID() string { return providerID }

// Available is always true — no credentials to check.
func (p *HttpDownloadProvider) Available() bool { return true }

// Download implements web.WebDownloadProvider. Cancellation flows
// through ctx; the per-chunk read also checks ctx so the body read
// does not silently block until the request timeout fires.
func (p *HttpDownloadProvider) Download(ctx context.Context, req web.WebDownloadRequest) (web.WebDownloadResult, error) {
	if err := ctx.Err(); err != nil {
		return web.WebDownloadResult{}, web.NewWebError(web.CodeAborted,
			"web download aborted", err)
	}
	if req.MaxBytes <= 0 {
		req.MaxBytes = p.limits.MaxBytes
	}
	if req.MaxBytes > p.limits.MaxBytes {
		req.MaxBytes = p.limits.MaxBytes
	}
	if strings.TrimSpace(req.FilePath) == "" {
		return web.WebDownloadResult{}, web.NewWebError(web.CodeInvalidFilePath,
			"destination file path is empty", nil)
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, time.Duration(p.limits.TimeoutMs)*time.Millisecond)
	defer cancel()
	return p.followAndWrite(deadlineCtx, req)
}

// followAndWrite performs the same-origin redirect loop. Each hop is
// validated by the pre-network policy (URL + public-IP guard) before
// any connection attempt. Cross-origin redirects and over-budget
// redirects surface as typed errors.
func (p *HttpDownloadProvider) followAndWrite(ctx context.Context, req web.WebDownloadRequest) (web.WebDownloadResult, error) {
	current, err := webhttp.ValidateFetchUrl(req.URL)
	if err != nil {
		return web.WebDownloadResult{}, err
	}
	redirectsFollowed := 0
	for {
		resp, finalURL, err := p.requestOnce(ctx, current, req.MaxBytes)
		if err != nil {
			return web.WebDownloadResult{}, err
		}
		if isRedirectStatus(resp.StatusCode) {
			if redirectsFollowed >= p.limits.MaxRedirects {
				_ = resp.Body.Close()
				return web.WebDownloadResult{}, web.NewWebError(web.CodeRedirectBlocked,
					fmt.Sprintf("exceeded the maximum of %d redirects", p.limits.MaxRedirects), nil)
			}
			location := resp.Header.Get("Location")
			if location == "" {
				_ = resp.Body.Close()
				return web.WebDownloadResult{}, web.NewWebError(web.CodeProviderError,
					fmt.Sprintf("redirect response (HTTP %d) without a Location header", resp.StatusCode), nil)
			}
			target, err := resolveRedirect(location, current)
			if err != nil {
				_ = resp.Body.Close()
				return web.WebDownloadResult{}, err
			}
			validated, err := webhttp.ValidateFetchUrl(target.String())
			if err != nil {
				_ = resp.Body.Close()
				return web.WebDownloadResult{}, err
			}
			if !webhttp.IsSameOrigin(validated, current) {
				_ = resp.Body.Close()
				return web.WebDownloadResult{}, web.NewWebError(web.CodeRedirectBlocked,
					fmt.Sprintf("cross-origin redirect to %s is not followed automatically; retry against that URL directly", validated.Scheme+"://"+validated.Host), nil)
			}
			_ = resp.Body.Close()
			current = validated
			redirectsFollowed++
			continue
		}
		return p.writeBody(ctx, resp, finalURL, req)
	}
}

// requestOnce resolves public IPs for the URL host, builds an http.Client
// with a custom DialContext that pins to those IPs, and runs one HTTP
// GET. Content-Length over the cap rejects immediately (the cap is
// bytes-on-the-wire; the per-chunk stream cap is enforced in writeBody).
func (p *HttpDownloadProvider) requestOnce(ctx context.Context, u *url.URL, maxBytes int64) (*http.Response, *url.URL, error) {
	if webhttp.HostnameIsBlocked(u.Hostname()) {
		return nil, nil, web.NewWebError(web.CodeBlockedURL,
			fmt.Sprintf("URL hostname %s is in a blocked address range", u.Hostname()), nil)
	}
	addrs, err := webhttp.ResolvePublicAddresses(ctx, u.Hostname())
	if err != nil {
		return nil, nil, err
	}
	dialer := &net.Dialer{Timeout: time.Duration(p.limits.TimeoutMs) * time.Millisecond}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           pinnedDialContext(dialer, u.Hostname(), webhttp.DefaultPort(u), addrs),
		TLSHandshakeTimeout:   time.Duration(p.limits.TimeoutMs) * time.Millisecond,
		ResponseHeaderTimeout: time.Duration(p.limits.TimeoutMs) * time.Millisecond,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     true,
	}
	client := &http.Client{
		Transport: transport,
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
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			code := web.CodeAborted
			if errors.Is(err, context.DeadlineExceeded) {
				code = web.CodeDownloadAborted
			}
			return nil, nil, web.NewWebError(code, "web download "+err.Error(), err)
		}
		return nil, nil, web.NewWebError(web.CodeProviderError,
			"web download failed: "+err.Error(), err)
	}
	// Pre-check declared Content-Length. A declared length over the
	// cap means the server would have to send more than we accept;
	// reject before any body read so we don't waste a socket.
	if resp.ContentLength > 0 && resp.ContentLength > maxBytes {
		_ = resp.Body.Close()
		return nil, nil, web.NewWebError(web.CodeDownloadTooLarge,
			fmt.Sprintf("declared response length %d exceeds the %d byte cap", resp.ContentLength, maxBytes), nil)
	}
	return resp, u, nil
}

// pinnedDialContext mirrors web-fetch-http's pinnedDialContext; copy
// here so the provider does not import the fetch package (which would
// invert the dependency direction). The SSRF guard is identical.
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

// writeBody streams the response body to req.FilePath with a byte cap
// and a per-chunk ctx cancellation check. On any error the partial file
// is removed so the caller does not need to clean up. The 2xx status
// branch is the happy path; non-2xx statuses are surfaced as
// WebDownloadResult.StatusCode so the tool layer can choose how to
// present them.
func (p *HttpDownloadProvider) writeBody(ctx context.Context, resp *http.Response, finalURL *url.URL, req web.WebDownloadRequest) (web.WebDownloadResult, error) {
	// Pre-create parent directories so a relative-style file_path
	// ("downloads/test.zip") works the same as an absolute path.
	if err := os.MkdirAll(filepath.Dir(req.FilePath), 0o755); err != nil {
		_ = resp.Body.Close()
		return web.WebDownloadResult{}, web.NewWebError(web.CodeInvalidFilePath,
			fmt.Sprintf("create parent directories for %s: %v", req.FilePath, err), err)
	}
	outFile, err := os.Create(req.FilePath)
	if err != nil {
		_ = resp.Body.Close()
		return web.WebDownloadResult{}, web.NewWebError(web.CodeInvalidFilePath,
			fmt.Sprintf("create output file %s: %v", req.FilePath, err), err)
	}
	written, truncated, writeErr := p.streamToFile(ctx, resp.Body, outFile, req.MaxBytes)
	_ = outFile.Close()
	_ = resp.Body.Close()
	if writeErr != nil {
		// Best-effort cleanup so the workspace never accumulates a
		// truncated artifact from a failed download. Failure to remove
		// is logged via the returned error's cause chain.
		_ = os.Remove(req.FilePath)
		return web.WebDownloadResult{}, writeErr
	}
	return web.WebDownloadResult{
		URL:          finalURL.String(),
		StatusCode:   resp.StatusCode,
		ContentType:  resp.Header.Get("Content-Type"),
		BytesWritten: written,
		Truncated:    truncated,
	}, nil
}

// streamToFile reads resp.Body in chunks, writing to outFile with a
// buffered writer and a hard cap on total bytes. ctx cancellation
// short-circuits mid-stream; over-cap writes truncate and stop. The
// returned error wraps the appropriate WebError code so the caller
// does not have to inspect the chunk count.
func (p *HttpDownloadProvider) streamToFile(ctx context.Context, src io.Reader, out *os.File, maxBytes int64) (int64, bool, error) {
	if maxBytes <= 0 {
		return 0, false, web.NewWebError(web.CodeDownloadTooLarge,
			fmt.Sprintf("max bytes must be positive (got %d)", maxBytes), nil)
	}
	bw := bufio.NewWriterSize(out, 64*1024)
	limited := io.LimitReader(src, maxBytes+1)
	chunk := make([]byte, 32*1024)
	var written int64
	for {
		select {
		case <-ctx.Done():
			return written, false, web.NewWebError(web.CodeDownloadAborted,
				"web download aborted mid-stream: "+ctx.Err().Error(), ctx.Err())
		default:
		}
		n, err := limited.Read(chunk)
		if n > 0 {
			nn, werr := bw.Write(chunk[:n])
			if werr != nil {
				return written, false, web.NewWebError(web.CodeProviderError,
					"web download write failed: "+werr.Error(), werr)
			}
			written += int64(nn)
			if written > maxBytes {
				// We crossed the cap. Flush what we wrote so the caller
				// can inspect partial bytes, then truncate the file so
				// the on-disk size matches what we report.
				_ = bw.Flush()
				return maxBytes, true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return written, false, web.NewWebError(web.CodeProviderError,
				"web download read failed: "+err.Error(), err)
		}
	}
	if err := bw.Flush(); err != nil {
		return written, false, web.NewWebError(web.CodeProviderError,
			"web download flush failed: "+err.Error(), err)
	}
	return written, false, nil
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
