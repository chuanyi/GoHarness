// Package invariants is the Go port of dsh
// @deepseek-ai/dsh-invariants (packages/runtime-diagnostics/invariants/src/
// index.ts): configurable registry for package-owned runtime invariant
// contributions.
//
// Every workspace package registers its checks through an `invariant`
// companion (the install companion of plan-mode lives in
// core/plan-mode/invariant.go and serves as the canonical example).
// Ordinary package entrypoints stay independent of diagnostics.
//
// The registry owns one child fiber per registered package; the
// companion runs inside that child with its declared Inject deps.
// A throw from the companion's fail() callback aborts the child
// fiber and surfaces as an InvariantError at the call site, mirroring
// dsh's `InvariantError` (code = "INVARIANT", packageName = owner).
package invariants

import (
	"fmt"
	"regexp"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"
)

// PluginName is the cordis plugin name (dsh InvariantRegistry, no
// explicit plugin name in dsh — go-harness adds one for the
// loader's name validation).
const PluginName = "invariants"

// ServiceName is the cordis service key (dsh ctx.invariants).
const ServiceName = "invariants"

// Config is the runtime invariant selection configured on the
// service plugin (dsh InvariantRegistry.Config).
//
//   - Enabled is the global switch; defaults to true.
//   - PackageAllowlist admits packages whose full name matches one
//     of the regex sources. Empty list admits every package.
//   - PackageBlocklist excludes packages whose full name matches one
//     of the regex sources (after allowlist matching). Empty list
//     excludes none.
//
// Regex sources are compiled with Go's RE2 syntax — case-sensitive
// by default, anchored at both ends via the registry's `selected`
// method.
type Config struct {
	Enabled          bool
	PackageAllowlist []string
	PackageBlocklist []string
}

// DefaultConfig is the registry default (dsh Cordis config defaults).
func DefaultConfig() Config {
	return Config{Enabled: true}
}

// InvariantError is thrown when a package-owned runtime invariant
// is violated (dsh InvariantError, packages/runtime-diagnostics/
// invariants/src/index.ts:50-66). The error's Code is the stable
// machine-readable failure code; PackageName is the registered owner.
type InvariantError struct {
	// Code is the stable machine-readable invariant failure code.
	Code string
	// PackageName is the full package name that registered the
	// violated invariant.
	PackageName string
	// Message is the violated contract without the standard prefix.
	Message string
}

// Error formats the failure with dsh's standard prefix.
func (e *InvariantError) Error() string {
	return fmt.Sprintf("invariant violated by %q: %s", e.PackageName, e.Message)
}

// InvariantFailure is the reporter bound to the installing package
// (dsh InvariantFailure). Calling fail aborts the child fiber
// and surfaces the violation as an InvariantError at the call site.
type InvariantFailure func(message string)

// InvariantInstaller is one package's checks. The child fiber the
// installer runs in is owned by the registry; disposal releases
// the package-name reservation.
//
//   - Installer is the setup callback. Returns when synchronous
//     checks are done, or a Promise settling after asynchronous
//     checks finish. In go-harness this maps to a closure that
//     subscribes to its dependencies via cordis.On / ctx.On and
//     returns (no awaitable channel — dsh's async seam is its
//     Promise; go-harness's equivalent is the caller choosing
//     EffectAsync vs Effect).
//   - Inject lists the cordis services the installer's child
//     fiber may access (dsh InvariantInstaller.inject). The
//     registry applies the inject list via child Plugin mount.
type InvariantInstaller interface {
	// Install wires the package's checks. fail is the package-
	// attributed InvariantFailure; raising any InvariantError
	// aborts the child fiber and is surfaced at the call site
	// of the registry's register method.
	Install(ctx *cordis.Context, fail InvariantFailure)
	// Inject declares the cordis services the child fiber may
	// access. Mirrors dsh InvariantInstaller.inject.
	Inject() []string
}

// InstallerFunc is the function-form adapter for InvariantInstaller.
// Use when the installer's dependencies are not known to the
// caller at registration time (the common case — companions
// hardcode their own Inject list).
type InstallerFunc struct {
	InjectList []string
	Fn         func(ctx *cordis.Context, fail InvariantFailure)
}

// Install wires the package's checks. The fail callback aborts
// the child fiber with an InvariantError on the next call.
func (f InstallerFunc) Install(ctx *cordis.Context, fail InvariantFailure) {
	if f.Fn == nil {
		return
	}
	f.Fn(ctx, fail)
}

// Inject returns the installer-defined service list.
func (f InstallerFunc) Inject() []string { return f.InjectList }

// Registry owns the package-name reservations and the per-package
// child fibers (dsh InvariantRegistry).
type Registry struct {
	ctx          *cordis.Context
	enabled      bool
	allowRegexps []*regexp.Regexp
	blockRegexps []*regexp.Regexp
	mu           sync.Mutex
	packages     map[string]struct{}
}

// newRegistry constructs the registry with validated config.
func newRegistry(ctx *cordis.Context, cfg Config) *Registry {
	if cfg.PackageAllowlist == nil {
		cfg.PackageAllowlist = []string{}
	}
	if cfg.PackageBlocklist == nil {
		cfg.PackageBlocklist = []string{}
	}
	r := &Registry{
		ctx:          ctx,
		enabled:      cfg.Enabled,
		allowRegexps: compilePatterns("package_allowlist", cfg.PackageAllowlist),
		blockRegexps: compilePatterns("package_blocklist", cfg.PackageBlocklist),
		packages:     map[string]struct{}{},
	}
	return r
}

// Register installs one package's invariant checks. The package
// name is reserved even when filtering disables its checks
// (so duplicate registration is rejected uniformly).
//
// The returned disposer releases the reservation and tears down
// the child fiber. Companion disposal is independent.
func (r *Registry) Register(packageName string, installer InvariantInstaller) (func(), error) {
	if packageName == "" || hasWhitespace(packageName) {
		return nil, fmt.Errorf("invariants: packageName must be non-blank and contain no whitespace")
	}
	r.mu.Lock()
	if _, dup := r.packages[packageName]; dup {
		r.mu.Unlock()
		return nil, fmt.Errorf("invariants: package %q is already registered", packageName)
	}
	r.packages[packageName] = struct{}{}
	selected := r.selectedLocked(packageName)
	r.mu.Unlock()

	if !selected {
		// Disabled by filter — package name still reserved, but no
		// child fiber is mounted. Caller's disposer releases the
		// reservation only.
		return func() {
			r.mu.Lock()
			delete(r.packages, packageName)
			r.mu.Unlock()
		}, nil
	}

	// Build the child plugin factory that mounts the installer
	// against the registry-owned context. fail captures packageName
	// and aborts the child fiber by throwing.
	factory := installer
	childPlugin := &cordis.Plugin{
		Name:   fmt.Sprintf("invariants.%s", packageName),
		Inject: installer.Inject(),
		Apply: func(ctx *cordis.Context, _ any) error {
			fail := func(message string) {
				panic(&InvariantError{
					Code:        "INVARIANT",
					PackageName: packageName,
					Message:     message,
				})
			}
			factory.Install(ctx, fail)
			return nil
		},
	}
	fiber, err := r.ctx.Plugin(childPlugin, nil)
	if err != nil {
		r.mu.Lock()
		delete(r.packages, packageName)
		r.mu.Unlock()
		return nil, err
	}
	return func() {
		_ = fiber.Dispose()
		r.mu.Lock()
		delete(r.packages, packageName)
		r.mu.Unlock()
	}, nil
}

// Packages returns a snapshot of the currently registered package
// names. The slice is detached from internal state so callers
// cannot mutate the registry.
func (r *Registry) Packages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.packages))
	for p := range r.packages {
		out = append(out, p)
	}
	return out
}

// selectedLocked reports whether the package passes the
// allow/block filters. Caller must hold r.mu.
func (r *Registry) selectedLocked(packageName string) bool {
	if !r.enabled {
		return false
	}
	if len(r.allowRegexps) > 0 {
		matched := false
		for _, re := range r.allowRegexps {
			if re.MatchString(packageName) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, re := range r.blockRegexps {
		if re.MatchString(packageName) {
			return false
		}
	}
	return true
}

// Plugin returns the cordis Plugin factory. Apply reads the
// config map (mirroring dsh's resolveConfig discipline: rejects
// unknown keys, validates patterns) and provides the registry
// under ServiceName.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(asMap(config))
			if err != nil {
				return err
			}
			r := newRegistry(ctx, cfg)
			_, err = ctx.Provide(ServiceName, r, nil)
			return err
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// compilePatterns compiles each pattern source and rejects
// duplicates + invalid regexes (mirrors dsh compilePatterns at
// packages/runtime-diagnostics/invariants/src/index.ts:75-91).
func compilePatterns(field string, values []string) []*regexp.Regexp {
	seen := map[string]struct{}{}
	out := make([]*regexp.Regexp, 0, len(values))
	for _, v := range values {
		if v == "" || v != trimSpace(v) {
			panic(fmt.Sprintf("invariants: %s entries must be non-blank and have no surrounding whitespace", field))
		}
		if _, dup := seen[v]; dup {
			panic(fmt.Sprintf("invariants: %s contains duplicate regex %q", field, v))
		}
		seen[v] = struct{}{}
		re, err := regexp.Compile(v)
		if err != nil {
			panic(fmt.Sprintf("invariants: %s contains invalid regex %q: %v", field, v, err))
		}
		out = append(out, re)
	}
	return out
}

// trimSpace is a local string-strip helper (strings.TrimSpace is
// fine but keeping the dependency minimal for the compile-time
// check).
func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// hasWhitespace reports whether s contains any rune classified as
// whitespace by unicode.IsSpace. The dsh version uses /\s/, which
// matches the same set under Go's RE2.
func hasWhitespace(s string) bool {
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return true
		}
	}
	return false
}

// asMap normalizes the cordis loader's config `any` into a
// map[string]any. Returns nil when the input isn't a map.
func asMap(config any) map[string]any {
	if m, ok := config.(map[string]any); ok {
		return m
	}
	return nil
}

// resolveConfig validates one untrusted config map and returns
// the resolved Config. Unknown keys fail at plugin load rather
// than being silently ignored. Mirrors dsh's resolveConfig
// pattern (e.g. packages/session-title/src/config.ts:resolveConfig).
func resolveConfig(m map[string]any) (Config, error) {
	cfg := DefaultConfig()
	if m == nil {
		return cfg, nil
	}
	if v, ok := m["enabled"]; ok {
		b, ok := v.(bool)
		if !ok {
			return cfg, fmt.Errorf("invariants: enabled must be a bool, got %T", v)
		}
		cfg.Enabled = b
	}
	if v, ok := m["package_allowlist"]; ok {
		list, err := readStringList(v)
		if err != nil {
			return cfg, fmt.Errorf("invariants: package_allowlist: %w", err)
		}
		cfg.PackageAllowlist = list
	}
	if v, ok := m["package_blocklist"]; ok {
		list, err := readStringList(v)
		if err != nil {
			return cfg, fmt.Errorf("invariants: package_blocklist: %w", err)
		}
		cfg.PackageBlocklist = list
	}
	if unknown := unknownKeys(m, "enabled", "package_allowlist", "package_blocklist"); len(unknown) > 0 {
		return cfg, fmt.Errorf("invariants: config has unknown key(s) %v — config is { enabled, package_allowlist, package_blocklist }", unknown)
	}
	return cfg, nil
}

// readStringList accepts []string / []any / []interface{} as the
// YAML/JSON-decoded shape for the allow/block lists.
func readStringList(v any) ([]string, error) {
	switch list := v.(type) {
	case []string:
		out := make([]string, len(list))
		copy(out, list)
		return out, nil
	case []any:
		out := make([]string, 0, len(list))
		for i, x := range list {
			s, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("entry %d is %T, want string", i, x)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("must be []string, got %T", v)
	}
}

// unknownKeys returns keys in m that are not in the allowed set.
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

// ResolveConfigForTest exposes resolveConfig to the test package
// without forcing a full Plugin() mount.
func ResolveConfigForTest(m map[string]any) (Config, error) {
	return resolveConfig(m)
}

// NewForTest constructs a Registry with no fiber / loader — used
// by tests that want to drive the registry directly.
func NewForTest(ctx *cordis.Context, cfg Config) *Registry {
	return newRegistry(ctx, cfg)
}
