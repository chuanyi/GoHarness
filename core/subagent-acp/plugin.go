// Package subagentacp is the Go port of @deepseek-ai/dsh-subagent-acp: an
// out-of-process ACP subagent backend. Each child spawns a fresh process
// running an ACP agent (Claude Code / Codex / any ACP-compliant binary)
// over stdio JSON-RPC, drives one child session, and owns cancellation
// and quiescent disposal.
//
// dsh parity:
//   - capabilities all-false (agentOptions / outputSchema / depthLimit /
//     toolFilter / persona): an out-of-process child cannot honor any of
//     them, so the service rejects a request needing any before Start runs.
//   - inheritsParentContext = false: no parent conversation crosses the
//     process boundary.
//   - Permission policy ("allow" / "reject") auto-answers the child's
//     session/request_permission RPCs without surfacing to a human.
//
// Reference SDK: github.com/coder/acp-go-sdk v0.13.5.
//
// Reference TS:
//   - deepseek-harness/packages/subagent/subagent-acp/src/index.ts
//   - deepseek-harness/packages/subagent/subagent-acp/src/run.ts
package subagentacp

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/subagent"
)

// init registers the plugin with the gocordis loader so that a blank
// import in boot/register.go triggers the side effect. The registry key
// ("subagent-acp") is the cordis.yml entry `name:` under which the
// deployment configures an instance.
func init() { loader.Register(Name, Plugin()) }

// Stable cordis plugin name.
const Name = "subagent-acp"

// PluginInject enumerates the services this plugin needs before Apply.
var PluginInject = []string{"subagents", "subprocess"}

// PermissionPolicy is the auto-answer policy for the child's
// session/request_permission requests (dsh PermissionPolicy).
type PermissionPolicy string

const (
	// PolicyAllow selects the first allow_* option offered by the child.
	PolicyAllow PermissionPolicy = "allow"
	// PolicyReject answers canceled to every permission request.
	PolicyReject PermissionPolicy = "reject"
)

// Config is the plugin configuration (dsh Config verbatim fields). The loader
// delivers it as a map[string]any; resolveConfig extracts and validates.
type Config struct {
	// ProviderName is the registry name under which this backend publishes
	// itself (default "acp"). The cordis config map key is providerName.
	ProviderName string
	// Command is the executable to spawn for each run (the child ACP
	// agent).
	Command string
	// Args is the argument list passed to Command.
	Args []string
	// Cwd optionally overrides the child's working directory AND its ACP
	// session cwd. Empty means inherit the delegating parent session's
	// workspace.
	Cwd string
	// Permission is the auto-answer policy (default PolicyReject).
	Permission PermissionPolicy
	// Env is the explicit environment forwarded to the child (e.g. the
	// child's own ANTHROPIC_API_KEY). The subprocess seam scrubs the
	// parent's ambient credentials before merging; an explicit key here
	// survives the scrub.
	Env map[string]string
	// DisposeEofGraceMs is the EOF-driven quiesce window for child flush
	// and teardown of nested subprocesses before the parent escalates to
	// a signal (default 6000).
	DisposeEofGraceMs int
	// DisposeGraceMs is the SIGTERM→SIGKILL escalation grace (default
	// 3000). Windows force-terminates directly.
	DisposeGraceMs int
}

// defaults returns the dsh-parity defaults (dsh Config.defaults).
func (c Config) defaults() Config {
	if c.ProviderName == "" {
		c.ProviderName = "acp"
	}
	if c.Permission == "" {
		c.Permission = PolicyReject
	}
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	if c.DisposeEofGraceMs == 0 {
		c.DisposeEofGraceMs = DefaultDisposeEofGraceMs
	}
	if c.DisposeGraceMs == 0 {
		c.DisposeGraceMs = DefaultDisposeGraceMs
	}
	return c
}

// resolveConfig extracts Config from the loader's map[string]any payload.
// It does NOT validate positive-finite here; validation runs in Apply.
func resolveConfig(raw any) (Config, error) {
	cfg := Config{}.defaults()
	m, ok := raw.(map[string]any)
	if !ok {
		// Loader delivers the raw YAML map; an unexpected payload type
		// means a developer wired the plugin wrong. Surface loud.
		if raw == nil {
			return cfg, fmt.Errorf("%s: config is required", Name)
		}
		return cfg, fmt.Errorf("%s: config must be a map, got %T", Name, raw)
	}
	if v, ok := m["providerName"].(string); ok && v != "" {
		cfg.ProviderName = v
	}
	if v, ok := m["command"].(string); ok {
		cfg.Command = v
	}
	if v, ok := m["args"].([]any); ok {
		for _, item := range v {
			if s, ok := item.(string); ok {
				cfg.Args = append(cfg.Args, s)
			}
		}
	}
	if v, ok := m["cwd"].(string); ok {
		cfg.Cwd = v
	}
	if v, ok := m["permission"].(string); ok {
		switch PermissionPolicy(v) {
		case PolicyAllow, PolicyReject:
			cfg.Permission = PermissionPolicy(v)
		default:
			return cfg, fmt.Errorf("%s: permission must be 'allow' or 'reject', got %q", Name, v)
		}
	}
	if v, ok := m["env"].(map[string]any); ok {
		for k, val := range v {
			if s, ok := val.(string); ok {
				cfg.Env[k] = s
			}
		}
	}
	if v, ok := m["disposeEofGraceMs"].(int); ok {
		cfg.DisposeEofGraceMs = v
	}
	if v, ok := m["disposeGraceMs"].(int); ok {
		cfg.DisposeGraceMs = v
	}
	return cfg, nil
}

// Plugin returns the registration plugin for the ACP subagent backend.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   Name,
		Inject: PluginInject,
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, raw any) error {
	cfg, err := resolveConfig(raw)
	if err != nil {
		return err
	}
	if cfg.Command == "" {
		return fmt.Errorf("%s: config.command is required", Name)
	}
	if err := assertPositiveFinite("disposeEofGraceMs", cfg.DisposeEofGraceMs); err != nil {
		return err
	}
	if err := assertPositiveFinite("disposeGraceMs", cfg.DisposeGraceMs); err != nil {
		return err
	}
	if cfg.Cwd != "" {
		if err := assertUsableCwd("config.cwd", cfg.Cwd); err != nil {
			return err
		}
	}
	runtime, ok := cordis.GetAs[*subagent.Runtime](ctx, "subagents")
	if !ok {
		return fmt.Errorf("%s: subagents service missing", Name)
	}
	provider := newAcpProvider(ctx, cfg)
	dispose, err := runtime.RegisterProvider(provider)
	if err != nil {
		return fmt.Errorf("%s: register provider %q: %w", Name, cfg.ProviderName, err)
	}
	ctx.Logger().Info("subagent-acp provider registered",
		"provider", cfg.ProviderName,
		"command", cfg.Command,
		"args", cfg.Args,
		"permission", string(cfg.Permission),
	)
	return ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
}

// DefaultDisposeEofGraceMs is the dsh-parity default for EOF-driven
// child flush + nested subprocess teardown grace.
const DefaultDisposeEofGraceMs = 6000

// DefaultDisposeGraceMs is the dsh-parity default for SIGTERM→SIGKILL
// escalation grace.
const DefaultDisposeGraceMs = 3000

// PositiveFiniteThreshold caps process graces at the Node setTimeout max
// (~24.8 days). ACP dsh uses MAX_TIMER_DELAY_MS from dsh-timeout; on the
// Go side we use a 32-bit safe int ceiling to defend against a typo.
const PositiveFiniteThreshold = 1 << 30 // ~12.4 days; well under overflow

func assertPositiveFinite(name string, v int) error {
	if v <= 0 || v > PositiveFiniteThreshold {
		return fmt.Errorf("%s: %s must be a positive integer ≤ %d, got %d",
			Name, name, PositiveFiniteThreshold, v)
	}
	return nil
}

// assertUsableCwd validates that path is an absolute, existing directory
// with X_OK. Used at load time (config.cwd) to fail loud before any run
// starts. dsh parity: statSync.isDirectory() AND accessSync(path, X_OK).
//
// Build-tag plumbing for X_OK probe lives in access_unix.go /
// access_windows.go so this file stays platform-agnostic.
func assertUsableCwd(label, path string) error {
	_, err := assertUsableCwdImpl(label, path)
	return err
}
