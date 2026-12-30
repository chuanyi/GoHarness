package mcpclient

// env expansion helper for the stdio env map and HTTP header values.
//
// The dsh `cordis.yml` example documents `Authorization: 'Bearer ${MCP_TOKEN}'`
// for streamable-http servers; we want that to actually work in go-harness
// too. Both the stdio `env` map and the streamable-http `headers` map are
// passed as plain strings today, so a literal value like `${MY_KEY}` would
// arrive at the subprocess unchanged. This helper expands `$VAR` and
// `${VAR}` against the host's ambient environment at spawn time.
//
// Security note: expansion happens BEFORE the credential-scrub step in
// mergeChildEnv, so a user who puts `${DEEPSEEK_API_KEY_other}` in their
// `env` block gets the actual value passed to the MCP subprocess (the
// scrubbed ambient `DEEPSEEK_API_KEY_other` is irrelevant — the explicit
// override layer is layered on top of the scrubbed ambient).
//
// Undefined variables expand to the empty string (os.ExpandEnv semantics).
// We don't error on missing keys because some users intentionally inject
// empty placeholders for tools that probe for them.

import "os"

// expandEnvMap applies os.ExpandEnv to every value of a string→string
// map, returning a new map. Keys are not expanded (env var names use a
// restricted character set that doesn't normally need it).
func expandEnvMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = os.ExpandEnv(v)
	}
	return out
}
