// typert-gateway trust: the Host-header fence that decides whether a
// /api/<method> caller is authorized. Loopback authorities (dsh
// api-request-trust.ts: 127.0.0.1, localhost, [::1]) are always accepted.
// Non-loopback callers must be added via (*Gateway).Trust(host). Privileged
// methods (settings.update / mutate, credentials.set / unset,
// llm.discoverModels, host.pickDirectory, host.openPath) are pinned to
// loopback regardless.
//
// Aligned with dsh api-request-trust.ts. Step 6 will replace the hardcoded
// privilegedMethods map below with a snapshot of typertregistry's
// PrivilegedMethods() once controllers register there.
//
// The Gateway struct itself lives in gateway.go (Step 3) — this file
// holds the helpers (isLoopbackHost) + the privilegedMethods table + the
// (g *Gateway) methods (Trust / authorized) that the wire layer calls.
package typertgateway

import (
	"net"
	"net/http"
	"strings"
)

// privilegedMethods are pinned to loopback (dsh PRIVILEGED_METHODS subset).
//
// Step 6 will replace this with a dynamic snapshot. For now we mirror
// apiproxy's hardcoded set verbatim so no regression slips in during the
// migration.
var privilegedMethods = map[string]bool{
	"host.pickDirectory":             true,
	"host.openPath":                  true,
	"settings.update":                true,
	"settings.mutate":                true,
	"credentials.set":                true,
	"credentials.unset":              true,
	"llm.discoverModels":             true,
	"llm/discoverModels":             true,
	"pluginManager/setPluginEnabled": true,
	"pluginManager.setPluginEnabled": true,
	"mcp/inventory":                  true,
	"mcp.inventory":                  true,
}

// Trust adds a trusted host authority (dsh trustedHosts).
func (g *Gateway) Trust(host string) {
	g.mu.Lock()
	g.trusted[host] = true
	g.mu.Unlock()
}

// isLoopbackHost reports whether the Host header is a loopback authority
// (dsh api-request-trust.ts: 127.0.0.1, localhost, [::1]).
func isLoopbackHost(host string) bool {
	h := host
	if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h, "]") {
		h = h[:i]
	}
	h = strings.Trim(h, "[]")
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// authorized checks the trust fence for a request and method.
func (g *Gateway) authorized(r *http.Request, method string) *RpcError {
	host := r.Host
	if !isLoopbackHost(host) {
		g.mu.RLock()
		trusted := g.trusted[host]
		g.mu.RUnlock()
		if !trusted {
			return &RpcError{Code: CodeForbidden, Message: "host not trusted: " + host}
		}
	}
	if privilegedMethods[method] && !isLoopbackHost(host) {
		return &RpcError{Code: CodeForbidden, Message: "method pinned to loopback: " + method}
	}
	return nil
}

// Authorized applies the /api trust fence to a raw HTTP route that
// bypasses the RPC envelope (e.g. the streaming file-upload route);
// method names the route for the privileged-method check.
func (g *Gateway) Authorized(r *http.Request, method string) *RpcError {
	return g.authorized(r, method)
}
