package shell

import (
	"strings"
)

// DefaultScrubPatterns are case-insensitive substrings matched against
// env var NAMES (not values). Any var whose name contains one of these
// is dropped from the inherited parent env. Mirrors dsh
// SENSITIVE_ENV_PATTERN in packages/subprocess/subprocess/src/index.ts.
var DefaultScrubPatterns = []string{"KEY", "PASSWORD", "SECRET", "TOKEN", "DSH_"}

// DefaultEnvOverrides are applied after the scrubbed parent env and
// before the caller env (dsh ENV_OVERRIDES in
// packages/shell/bash-local/src/index.ts).
var DefaultEnvOverrides = map[string]string{
	"NO_COLOR":  "1",
	"TERM":      "dumb",
	"PAGER":     "cat",
	"GIT_PAGER": "cat",
}

// ScrubEnv returns parent with every entry whose key matches any
// pattern (case-insensitive substring) removed.
func ScrubEnv(parent []string, patterns []string) []string {
	if len(patterns) == 0 {
		return parent
	}
	upper := upperPatterns(patterns)
	out := make([]string, 0, len(parent))
	for _, kv := range parent {
		eq := strings.IndexByte(kv, '=')
		if eq < 0 {
			continue
		}
		if matchAny(kv[:eq], upper) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func upperPatterns(patterns []string) []string {
	out := make([]string, len(patterns))
	for i, p := range patterns {
		out[i] = strings.ToUpper(p)
	}
	return out
}

func matchAny(s string, upperPatterns []string) bool {
	up := strings.ToUpper(s)
	for _, p := range upperPatterns {
		if strings.Contains(up, p) {
			return true
		}
	}
	return false
}

// MergeEnv builds the final env in priority order (lowest → highest):
//  1. parent env (scrubbed of scrubPatterns)
//  2. overrides (DefaultEnvOverrides)
//  3. extra (caller env)
//  4. dsh (trusted DSH_* layer)
//
// Each later layer overwrites earlier on key conflict. When isWindows
// is true, keys merge case-insensitively (dsh subprocess-local/
// spawn.ts:37-47: childEnv rebuilds Windows env with uppercased keys
// for case-insensitive override detection).
func MergeEnv(parent []string, overrides, extra, dsh map[string]string,
	scrubPatterns []string, isWindows bool) []string {
	scrubbed := ScrubEnv(parent, scrubPatterns)

	final := make(map[string]string, len(scrubbed)+len(overrides)+len(extra)+len(dsh))
	// seenKeys stores the canonical (display) casing for each
	// lowercased key on Windows; on non-Windows we keep the original
	// key verbatim. The first-seen casing wins for the canonical key
	// so subsequent writes for the same lowercase key still overwrite.
	seenKeys := make(map[string]string)

	set := func(k, v string) {
		key := k
		if isWindows {
			lk := strings.ToLower(k)
			if existing, ok := seenKeys[lk]; ok {
				key = existing
			} else {
				seenKeys[lk] = k
			}
		}
		final[key] = v
	}

	// Layer 1: scrubbed parent env (preserves insertion order keys,
	// values mapped through final map).
	for _, kv := range scrubbed {
		eq := strings.IndexByte(kv, '=')
		if eq < 0 {
			continue
		}
		set(kv[:eq], kv[eq+1:])
	}
	// Layer 2: overrides.
	for k, v := range overrides {
		set(k, v)
	}
	// Layer 3: caller env.
	for k, v := range extra {
		set(k, v)
	}
	// Layer 4: trusted DSH_* env.
	for k, v := range dsh {
		set(k, v)
	}

	out := make([]string, 0, len(final))
	for k, v := range final {
		out = append(out, k+"="+v)
	}
	return out
}
