package webhttp

import (
	"context"
	"fmt"
	"net"

	"go-harness/core/web"
)

// ResolvePublicAddresses resolves hostname through the system resolver
// and returns only the addresses that are NOT in a blocked range (see
// IsBlockedIP). An empty result is reported as WEB_PROVIDER_ERROR with
// cause so the tool layer can surface "no public IP available" as the
// failure rather than silently picking the first one.
//
// v1 simplification: we use the default resolver and a single LookupIPAddr
// call. The dsh ipaddr.js-grade logic (NAT64 detection, dual-stack
// preference ordering) is deferred.
func ResolvePublicAddresses(ctx context.Context, hostname string) ([]net.IPAddr, error) {
	if hostname == "" {
		return nil, web.NewWebError(web.CodeInvalidURL,
			"hostname is empty", nil)
	}
	// Static literal check first — saves a DNS roundtrip for the common
	// "user typed 127.0.0.1" case and rejects before any UDP/TCP attempt.
	if ip, ok := IsLiteralIP(hostname); ok {
		if IsBlockedIP(ip) {
			return nil, web.NewWebError(web.CodeBlockedURL,
				fmt.Sprintf("URL hostname %s resolves to a blocked address range", hostname), nil)
		}
		return []net.IPAddr{{IP: ip}}, nil
	}
	resolver := &net.Resolver{}
	addrs, err := resolver.LookupIPAddr(ctx, hostname)
	if err != nil {
		return nil, web.NewWebError(web.CodeProviderError,
			fmt.Sprintf("DNS lookup for %s failed: %v", hostname, err), err)
	}
	out := make([]net.IPAddr, 0, len(addrs))
	for _, a := range addrs {
		if IsBlockedIP(a.IP) {
			continue
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil, web.NewWebError(web.CodeBlockedURL,
			fmt.Sprintf("no public IP address for %s after filtering blocked ranges", hostname), nil)
	}
	return out, nil
}
