package toolweb

import "go-harness/core/web"

// NewTestRuntime exposes a test-only constructor for the web.WebRuntime.
// Defined in a separate _test.go file (vs production runtime.go) so
// production code is not exposed to test-only surfaces. The runtime
// itself is the production constructor; this just provides a no-config
// convenience for tests that don't care about the configured-id fields.
func NewTestRuntimeForToolWeb() *web.WebRuntime {
	rt, _ := web.NewWebRuntime(web.RuntimeConfig{})
	return rt
}
