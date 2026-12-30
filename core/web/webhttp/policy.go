// Package webhttp bundles the network-policy primitives shared by the
// go-harness HTTP web providers (web-fetch-http, web-download-http).
// Both providers perform public HTTP(S) retrieval on behalf of model-
// driven tools, so they share the same pre-network SSRF / URL hygiene
// rules and the same post-fetch content-type classification. Keeping
// these in a single leaf package avoids two providers drifting on
// "is this URL safe to dial".
//
// The exported surface is intentionally narrow: URL validation, same-
// origin checks, blocked-IP predicates, and a content-type → body-kind
// classifier. Providers own everything else (transport, redirect loop,
// body read/write).
//
// dsh parity (packages/web/web-fetch-http/src/policy.ts + classifier
// helpers): identical rules, exposed as exported Go functions because
// both fetch-http and download-http need them.
package webhttp

import (
	"net"
	"net/url"
	"strings"

	"go-harness/core/web"
)

// MaxRequestURLLength is the upper bound on the URL string accepted by
// ValidateFetchUrl (dsh WEB_FETCH_MAX_URL_LENGTH).
const MaxRequestURLLength = 2048

// ParseFetchUrl applies the network-independent transport restrictions
// to a raw URL: HTTP(S) only and no embedded credentials. Providers
// apply this before resolving a destination.
func ParseFetchUrl(input string) (*url.URL, error) {
	u, err := url.Parse(input)
	if err != nil {
		return nil, web.NewWebError(web.CodeInvalidURL,
			"invalid URL: "+input, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, web.NewWebError(web.CodeInvalidURL,
			"unsupported URL scheme "+u.Scheme+" (only http and https are allowed)", nil)
	}
	if u.User != nil {
		// url.URL.User carries username / passwordinfo separately. Either
		// field set is rejected — embedded credentials are not allowed.
		return nil, web.NewWebError(web.CodeBlockedURL,
			"credentials in URLs are not allowed", nil)
	}
	return u, nil
}

// ValidateFetchUrl applies the full pre-network policy: bounded length plus
// the ParseFetchUrl checks. Public-address resolution runs after this.
func ValidateFetchUrl(input string) (*url.URL, error) {
	if len(input) > MaxRequestURLLength {
		return nil, web.NewWebError(web.CodeInvalidURL,
			"URL exceeds the maximum length of "+itoa(MaxRequestURLLength), nil)
	}
	return ParseFetchUrl(input)
}

// itoa is a tiny base-10 int formatter (avoids pulling fmt for one
// constant-path use; the error string stays identical to the dsh
// implementation).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	buf := [20]byte{}
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// ClassifyContentType maps a Content-Type header to a decode kind
// (dsh classifyContentType). Unsupported types return the empty string;
// providers that require text content report WEB_UNSUPPORTED_CONTENT_TYPE.
// Binary-download providers skip this call entirely.
func ClassifyContentType(contentType string) string {
	mime := strings.TrimSpace(strings.ToLower(stripParam(contentType)))
	if mime == "" {
		return ""
	}
	if mime == "text/html" || mime == "application/xhtml+xml" {
		return web.BodyKindHTML
	}
	if strings.HasPrefix(mime, "text/") {
		return web.BodyKindText
	}
	if mime == "application/json" || mime == "application/xml" {
		return web.BodyKindText
	}
	if strings.HasSuffix(mime, "+json") || strings.HasSuffix(mime, "+xml") {
		return web.BodyKindText
	}
	return ""
}

// stripParam removes the `; charset=...` (or any parameter) tail from a
// Content-Type header so the bare MIME type is what classify sees.
func stripParam(ct string) string {
	if i := strings.Index(ct, ";"); i >= 0 {
		return ct[:i]
	}
	return ct
}

// ParseCharset returns the `charset` parameter of a Content-Type header
// (lower-cased) or empty when absent. Providers feed this label to the
// decoder factory so a non-UTF-8 response is decoded with its declared
// encoding rather than silently mangled.
func ParseCharset(contentType string) string {
	// The header shape is: `mime/type; param=value; charset=NAME`.
	// We only care about the `charset` parameter; other params are ignored.
	parts := strings.Split(contentType, ";")
	for _, p := range parts[1:] {
		p = strings.TrimSpace(p)
		if len(p) < len("charset=") {
			continue
		}
		if !strings.EqualFold(p[:len("charset=")], "charset=") {
			continue
		}
		value := strings.TrimSpace(p[len("charset="):])
		value = strings.Trim(value, `"`)
		return strings.ToLower(value)
	}
	return ""
}

// DefaultPort returns the URL's explicit port, or the well-known port
// for its scheme (https→443, http→80) when the URL omits one. Used by
// the providers' pinnedDialContext so a `https://example.com/path`
// request dials `ip:443` instead of `ip:0` (Go's stdlib interprets
// `net.JoinHostPort(ip, "")` as port 0, which fails on Windows:
// `connectex: The requested address is not valid`).
//
// dsh parity: the dsh providers leave the URL's port intact and use a
// custom `lookup` callback that returns only the IP; undici recombines
// the IP with the URL's port automatically. The Go stdlib has no
// equivalent split path, so we default the port here before handing it
// to `net.JoinHostPort`.
func DefaultPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch u.Scheme {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// IsSameOrigin reports whether two URLs share scheme + hostname + port.
// A redirect that crosses origins is refused so each new origin requires
// a fresh tool call and public-address validation.
func IsSameOrigin(a, b *url.URL) bool {
	if a.Scheme != b.Scheme {
		return false
	}
	if a.Hostname() != b.Hostname() {
		return false
	}
	// url.URL treats default ports as the empty string; explicit :80 / :443
	// must match. Compare on Port() which already applies this normalization.
	return a.Port() == b.Port()
}

// IsBlockedIP reports whether ip is not safe to connect to from a
// model-driven fetch. Coverage:
//   - loopback (127.0.0.0/8, ::1)
//   - private RFC1918 (10/8, 172.16/12, 192.168/16, fc00::/7)
//   - link-local unicast (169.254/16, fe80::/10)
//   - link-local multicast
//   - interface-local multicast (ff02::/16 last hop)
//   - multicast (224.0.0.0/4, ff00::/8)
//   - unspecified (0.0.0.0, ::)
//
// v1 simplification: IPv6-mapped IPv4 (::ffff:127.0.0.1) is checked via
// net.IP.To4() first so loopback in v4-mapped form is caught by the
// IsLoopback predicate; the dsh ipaddr.js-grade NAT64 host classification
// is deferred (see docs/migration.md).
func IsBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	// Normalize v4-in-v6 to its v4 form so the predicates see the right
	// address family. To4 returns nil for true v6 addresses.
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

// IsLiteralIP reports whether host is an IP literal (v4 or v6, with or
// without brackets). Returns the parsed IP and ok=true when literal;
// otherwise returns nil, false. Bracketed IPv6 ([::1]) is unwrapped.
func IsLiteralIP(host string) (net.IP, bool) {
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if ip := net.ParseIP(host); ip != nil {
		return ip, true
	}
	return nil, false
}

// HostnameIsBlocked returns true when the URL hostname is itself an IP
// literal that falls in a blocked range. Host names that resolve to
// private addresses via DNS are caught separately at resolve time.
func HostnameIsBlocked(hostname string) bool {
	ip, ok := IsLiteralIP(hostname)
	if !ok {
		return false
	}
	return IsBlockedIP(ip)
}
