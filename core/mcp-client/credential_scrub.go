package mcpclient

import (
	"os"
	"regexp"
	"strings"
)

// scrubKeyPattern matches credential-shaped ambient variable names (dsh
// dsh-subprocess scrubbedParentEnv: case-insensitive substring match on
// KEY|PASSWORD|SECRET|TOKEN). Note this is substring, not whole-key, so
// MY_TOKEN_FOO is dropped.
var scrubKeyPattern = regexp.MustCompile(`(?i)(KEY|PASSWORD|SECRET|TOKEN)`)

// dshAmbientPattern matches ambient DSH_* names that should not leak into
// MCP server child processes (matches dsh dsh-subprocess behavior).
var dshAmbientPattern = regexp.MustCompile(`^DSH_`)

// scrubbedParentEnv returns the ambient environment with credential-shaped
// keys and ambient DSH_* keys removed (dsh dsh-subprocess.scrubbedParentEnv
// parity). The MCP server's configured `env` is merged on top of this so
// explicit overrides always survive.
//
// This is a network trust boundary: every key value flows into a child
// process we may not control, so we err on the side of dropping more
// rather than less. Callers that need to forward ambient values must do so
// explicitly through the plugin config's `env` map.
func scrubbedParentEnv() map[string]string {
	out := make(map[string]string, 32)
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := kv[:eq]
		if scrubKeyPattern.MatchString(key) {
			continue
		}
		if dshAmbientPattern.MatchString(key) {
			continue
		}
		out[key] = kv[eq+1:]
	}
	return out
}

// mergeChildEnv composes the child environment: scrubbed ambient parent
// env PLUS the configured explicit env (configured env wins on conflict).
// Matches dsh transport.ts buildChildEnv.
func mergeChildEnv(extra map[string]string) []string {
	sc := scrubbedParentEnv()
	// Start with scrubbed ambient as []string of KEY=VALUE.
	env := make([]string, 0, len(sc)+len(extra))
	for k, v := range sc {
		env = append(env, k+"="+v)
	}
	// Layer explicit overrides; if a key is already present, replace its
	// value (semantically a merge-on-top of a map is the same as setting
	// os.Setenv; here we keep the first occurrence in the slice but
	// emit the override by removing any prior match).
	for k, v := range extra {
		prefix := k + "="
		replaced := false
		for i, e := range env {
			if strings.HasPrefix(e, prefix) {
				env[i] = prefix + v
				replaced = true
				break
			}
		}
		if !replaced {
			env = append(env, prefix+v)
		}
	}
	return env
}
