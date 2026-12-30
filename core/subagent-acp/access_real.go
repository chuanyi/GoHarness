package subagentacp

// assertUsableCwdReal is the shared implementation used by both
// plugin.go (load-time validation) and provider.go (per-start fallback).
// The body lives in provider.go; this trampoline keeps the build tags
// out of the loading-order flow.
func assertUsableCwdImpl(label, path string) (string, error) {
	return assertUsableCwdImplReal(label, path)
}
