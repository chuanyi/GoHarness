package planmode

import "fmt"

// Config is the resolved and validated plan-mode plugin configuration
// (dsh PlanModeConfig, packages/plan/plan-mode/src/index.ts:64-67).
//
// The deployment-owned `Section` is rendered as the `plan:policy`
// system-prompt section while plan mode is active. Deployments that
// need stricter / looser guidance supply it via the cordis.yml
// entry's config: { section: ... } block; the loader passes the map
// to Plugin.Apply which calls resolveConfig.
//
// The default is DefaultPlanExitPrompt (types.go) — the dsh
// bundle's own section text. A nil/missing config yields the
// same default; an empty/whitespace section is rejected because
// plan mode with no guidance degrades to a silent no-op.
type Config struct {
	// Section is the deployment-owned plan guidance. Required,
	// non-empty. Mirrors dsh's resolveConfig invariant at
	// packages/plan/plan-mode/src/index.ts:100-113 (rejects
	// non-string, blank, and unknown fields at plugin load).
	Section string
}

// resolveConfig validates one untrusted config map (yaml-decoded
// via the cordis loader) and returns the detached resolved
// config. Mirrors dsh PlanModeConfig.resolveConfig at
// packages/plan/plan-mode/src/index.ts:100-113.
func resolveConfig(m map[string]any) (Config, error) {
	cfg := Config{Section: DefaultPlanExitPrompt}
	if m == nil {
		return cfg, nil
	}
	section, ok := m["section"]
	if !ok {
		return cfg, nil // no override → keep the default
	}
	str, ok := section.(string)
	if !ok {
		return cfg, fmt.Errorf("plan-mode: section must be a string, got %T", section)
	}
	if str == "" {
		return cfg, fmt.Errorf("plan-mode: section must be non-empty")
	}
	// Reject unknown keys — same discipline as dsh's resolveConfig.
	if unknown := unknownKeys(m, "section"); len(unknown) > 0 {
		return cfg, fmt.Errorf("plan-mode: config has unknown key(s) %v — config is { section }", unknown)
	}
	cfg.Section = str
	return cfg, nil
}

// unknownKeys returns the keys in m that are not in the allowed
// set. Used by resolveConfig to reject typos / accidental
// carry-overs from neighboring plugin configs.
func unknownKeys(m map[string]any, allowed ...string) []string {
	allow := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allow[k] = struct{}{}
	}
	var unknown []string
	for k := range m {
		if _, ok := allow[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	return unknown
}

// asMap normalizes the cordis loader's config `any` into a
// map[string]any. Returns nil when the input isn't a map (the
// cordis.yml contract is `config: { key: value }` — anything else
// is a misconfiguration).
func asMap(config any) map[string]any {
	if m, ok := config.(map[string]any); ok {
		return m
	}
	return nil
}

// ResolveConfigForTest exposes resolveConfig to the test package
// without forcing a full Plugin() mount. The function is
// package-private in production; the test wrapper keeps the
// surface intentional.
func ResolveConfigForTest(m map[string]any) (Config, error) {
	return resolveConfig(m)
}
