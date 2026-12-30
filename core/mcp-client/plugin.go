package mcpclient

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	mcpresources "go-harness/core/mcp-resources"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
)

// PluginName is the cordis plugin name (dsh `mcp-client`).
const PluginName = "mcp-client"

// DefaultToolCallTimeoutMs is the per-call timeout when a server does not
// override it (dsh parity: 60_000 ms).
const DefaultToolCallTimeoutMs = 60_000

// ServerNamePattern restricts the local `serverName` namespace (dsh parity:
// `[A-Za-z0-9_-]{1,32}`).
var serverNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// MaxTimerDelayMs is the upper bound on individual delay values (dsh
// dsh-timeout.MAX_TIMER_DELAY_MS = 2_147_000_000 ms).
const MaxTimerDelayMs = 2_147_000_000

// ReconnectDefaultsShape is the per-outage exponential-backoff budget
// (dsh RECONNECT_DEFAULTS parity). Tests use AsResolved() to skip the
// ValidateConfig path.
type ReconnectDefaultsShape struct {
	Enabled        bool
	InitialDelayMs int
	MaxDelayMs     int
	MaxAttempts    int
}

// AsResolved returns the defaults as a fully validated resolved policy.
func (d ReconnectDefaultsShape) AsResolved() ResolvedReconnectPolicy {
	return ResolvedReconnectPolicy(d)
}

// ReconnectDefaults is the singleton default policy.
var ReconnectDefaults = ReconnectDefaultsShape{
	Enabled:        true,
	InitialDelayMs: 500,
	MaxDelayMs:     30_000,
	MaxAttempts:    10,
}

// StdioConfig selects child-process stdio transport.
type StdioConfig struct {
	Transport          string            `json:"transport"` // always "stdio"
	ServerName         string            `json:"serverName"`
	Command            string            `json:"command"`
	Args               []string          `json:"args"`
	Env                map[string]string `json:"env"`
	Cwd                string            `json:"cwd"`
	ToolCallTimeoutMs  int               `json:"toolCallTimeoutMs"`
	FailOnStartupError bool              `json:"failOnStartupError"`
	Reconnect          *ReconnectConfig  `json:"reconnect,omitempty"`
}

// StreamableHTTPConfig selects Streamable HTTP transport (Step 3 will
// implement the runtime; this struct exists so Apply can validate it now).
type StreamableHTTPConfig struct {
	Transport          string            `json:"transport"` // always "streamable-http"
	ServerName         string            `json:"serverName"`
	URL                string            `json:"url"`
	Headers            map[string]string `json:"headers"`
	ToolCallTimeoutMs  int               `json:"toolCallTimeoutMs"`
	FailOnStartupError bool              `json:"failOnStartupError"`
	Reconnect          *ReconnectConfig  `json:"reconnect,omitempty"`
}

// ReconnectConfig is the optional auto-reconnect policy.
type ReconnectConfig struct {
	Enabled        *bool `json:"enabled,omitempty"`
	InitialDelayMs *int  `json:"initialDelayMs,omitempty"`
	MaxDelayMs     *int  `json:"maxDelayMs,omitempty"`
	MaxAttempts    *int  `json:"maxAttempts,omitempty"`
}

// Config is the union (stdio OR streamable-http).
type Config struct {
	Stdio          *StdioConfig
	StreamableHTTP *StreamableHTTPConfig
}

// ResolvedReconnectPolicy is the frozen policy the supervisor runs (dsh
// ResolvedReconnectPolicy parity).
type ResolvedReconnectPolicy struct {
	Enabled        bool
	InitialDelayMs int
	MaxDelayMs     int
	MaxAttempts    int
}

// ResolveReconnectPolicy materializes raw config into a fully validated
// policy. Mirrors dsh connection.ts resolveReconnectPolicy: defaults are
// always applied, every bound is re-judged, misconfiguration fails here.
func ResolveReconnectPolicy(rc *ReconnectConfig, path string) (ResolvedReconnectPolicy, error) {
	p := ReconnectDefaults.AsResolved()
	if rc != nil {
		if rc.Enabled != nil {
			p.Enabled = *rc.Enabled
		}
		if rc.InitialDelayMs != nil {
			p.InitialDelayMs = *rc.InitialDelayMs
		}
		if rc.MaxDelayMs != nil {
			p.MaxDelayMs = *rc.MaxDelayMs
		}
		if rc.MaxAttempts != nil {
			p.MaxAttempts = *rc.MaxAttempts
		}
	}
	if p.InitialDelayMs <= 0 || p.InitialDelayMs > MaxTimerDelayMs {
		return p, fmt.Errorf("%s.initialDelayMs must be a positive integer no greater than %d", path, MaxTimerDelayMs)
	}
	if p.MaxDelayMs <= 0 || p.MaxDelayMs > MaxTimerDelayMs {
		return p, fmt.Errorf("%s.maxDelayMs must be a positive integer no greater than %d", path, MaxTimerDelayMs)
	}
	if p.InitialDelayMs > p.MaxDelayMs {
		return p, fmt.Errorf("%s.initialDelayMs must be less than or equal to maxDelayMs", path)
	}
	if p.MaxAttempts < 1 {
		return p, fmt.Errorf("%s.maxAttempts must be a positive integer", path)
	}
	return p, nil
}

// validateStdio / validateStreamableHTTP verify per-transport required
// fields. Returns an error on malformed input; the loader then refuses
// the plugin at apply() time.
func validateStdio(c StdioConfig, path string) error {
	if c.Transport != "" && c.Transport != "stdio" {
		return fmt.Errorf("%s: stdio transport field must be \"stdio\" or empty", path)
	}
	if !serverNamePattern.MatchString(c.ServerName) {
		return fmt.Errorf("%s.serverName must match [A-Za-z0-9_-]{1,32}", path)
	}
	if c.Command == "" {
		return fmt.Errorf("%s.command is required", path)
	}
	if _, err := ResolveReconnectPolicy(c.Reconnect, path+".reconnect"); err != nil {
		return err
	}
	return nil
}

func validateStreamableHTTP(c StreamableHTTPConfig, path string) error {
	if c.Transport != "" && c.Transport != "streamable-http" {
		return fmt.Errorf("%s: streamable-http transport field must be \"streamable-http\" or empty", path)
	}
	if !serverNamePattern.MatchString(c.ServerName) {
		return fmt.Errorf("%s.serverName must match [A-Za-z0-9_-]{1,32}", path)
	}
	if c.URL == "" {
		return fmt.Errorf("%s.url is required", path)
	}
	if _, err := ResolveReconnectPolicy(c.Reconnect, path+".reconnect"); err != nil {
		return err
	}
	return nil
}

// fillDefaults fills unset defaults after validation. Safe to call on a
// zero-valued config; the discriminator decides which branch to fill.
func fillDefaults(cfg *Config) {
	if cfg.Stdio != nil && cfg.Stdio.ToolCallTimeoutMs == 0 {
		cfg.Stdio.ToolCallTimeoutMs = DefaultToolCallTimeoutMs
	}
	if cfg.StreamableHTTP != nil && cfg.StreamableHTTP.ToolCallTimeoutMs == 0 {
		cfg.StreamableHTTP.ToolCallTimeoutMs = DefaultToolCallTimeoutMs
	}
}

// --- Active-field helpers ---------------------------------------------

func (c Config) activeServerName() string {
	if c.Stdio != nil {
		return c.Stdio.ServerName
	}
	return c.StreamableHTTP.ServerName
}

func (c Config) activeReconnect() *ReconnectConfig {
	if c.Stdio != nil {
		return c.Stdio.Reconnect
	}
	return c.StreamableHTTP.Reconnect
}

func (c Config) activeToolTimeoutMs() int {
	if c.Stdio != nil {
		if c.Stdio.ToolCallTimeoutMs > 0 {
			return c.Stdio.ToolCallTimeoutMs
		}
	}
	if c.StreamableHTTP != nil {
		if c.StreamableHTTP.ToolCallTimeoutMs > 0 {
			return c.StreamableHTTP.ToolCallTimeoutMs
		}
	}
	return DefaultToolCallTimeoutMs
}

func (c Config) activeFailOnStart() bool {
	if c.Stdio != nil {
		return c.Stdio.FailOnStartupError
	}
	return c.StreamableHTTP.FailOnStartupError
}

// TransportKind returns "stdio" or "streamable-http" for the active branch.
// Used by the supervisor (Step 2) to pick the transport factory.
func (c Config) TransportKind() string {
	if c.Stdio != nil {
		return "stdio"
	}
	if c.StreamableHTTP != nil {
		return "streamable-http"
	}
	return ""
}

// --- Per-scope serverName reservation ---------------------------------

// activeServerNames is the per-scope reservation registry (dsh parity:
// two mcp-client instances inside one scope may not share a serverName).
// Subagent scopes (Phase 4) reuse names from the root scope; in Step 1
// we only have a single root scope, but the seam is here.
var (
	reserveMu     sync.Mutex
	activeServers = map[any]map[string]string{} // scope -> serverName -> instanceID
)

func reserveServerName(scope any, serverName, instanceID string) error {
	reserveMu.Lock()
	defer reserveMu.Unlock()
	names, ok := activeServers[scope]
	if !ok {
		names = map[string]string{}
		activeServers[scope] = names
	}
	if existing, dup := names[serverName]; dup && existing != instanceID {
		return fmt.Errorf("mcp-client: serverName %q is already in use by another mcp-client instance — pick a unique serverName in cordis.yml", serverName)
	}
	names[serverName] = instanceID
	return nil
}

func releaseServerName(scope any, serverName, instanceID string) {
	reserveMu.Lock()
	defer reserveMu.Unlock()
	if names, ok := activeServers[scope]; ok {
		if existing, found := names[serverName]; found && existing == instanceID {
			delete(names, serverName)
		}
		if len(names) == 0 {
			delete(activeServers, scope)
		}
	}
}

// --- Config parsing from cordis YAML ----------------------------------

// ParseConfig decodes a cordis.yml config map into a typed Config and
// fills defaults. Validation errors fail the plugin at apply() time.
//
// Mirrors dsh apply()'s Config schema gate (schemastery Validate), but
// here it's plain Go so the loader gets a clean error string.
func ParseConfig(raw any, path string) (Config, error) {
	if raw == nil {
		return Config{}, fmt.Errorf("%s: missing config block", path)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return Config{}, fmt.Errorf("%s: config must be an object", path)
	}
	// Allow both discriminator-first and a few alt shapes for ergonomic
	// YAML. If `transport` is missing, default to stdio when `command`
	// is present; else streamable-http when `url` is present.
	transport, _ := m["transport"].(string)
	if transport == "" {
		if _, hasURL := m["url"]; hasURL {
			transport = "streamable-http"
		} else if _, hasCmd := m["command"]; hasCmd {
			transport = "stdio"
		} else {
			return Config{}, fmt.Errorf("%s.transport is required (stdio or streamable-http)", path)
		}
	}
	switch transport {
	case "stdio":
		c, err := decodeStdio(m)
		if err != nil {
			return Config{}, err
		}
		if err := validateStdio(c, path); err != nil {
			return Config{}, err
		}
		fillDefaults(&Config{Stdio: &c})
		return Config{Stdio: &c}, nil
	case "streamable-http":
		c, err := decodeStreamableHTTP(m)
		if err != nil {
			return Config{}, err
		}
		if err := validateStreamableHTTP(c, path); err != nil {
			return Config{}, err
		}
		fillDefaults(&Config{StreamableHTTP: &c})
		return Config{StreamableHTTP: &c}, nil
	default:
		return Config{}, fmt.Errorf("%s.transport must be \"stdio\" or \"streamable-http\", got %q", path, transport)
	}
}

func decodeStdio(m map[string]any) (StdioConfig, error) {
	c := StdioConfig{Transport: "stdio"}
	if v, ok := m["serverName"].(string); ok {
		c.ServerName = v
	}
	if v, ok := m["command"].(string); ok {
		c.Command = v
	}
	if v, ok := m["args"].([]any); ok {
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return c, fmt.Errorf("stdio.args must be an array of strings")
			}
			c.Args = append(c.Args, s)
		}
	}
	if v, ok := m["env"].(map[string]any); ok {
		c.Env = make(map[string]string, len(v))
		for k, val := range v {
			s, ok := val.(string)
			if !ok {
				return c, fmt.Errorf("stdio.env.%s must be a string", k)
			}
			c.Env[k] = s
		}
	}
	if v, ok := m["cwd"].(string); ok {
		c.Cwd = v
	}
	c.ToolCallTimeoutMs = decodeInt(m, "toolCallTimeoutMs")
	if v, ok := m["failOnStartupError"].(bool); ok {
		c.FailOnStartupError = v
	}
	if rc, ok := m["reconnect"].(map[string]any); ok {
		decoded := decodeReconnect(rc)
		c.Reconnect = &decoded
	}
	return c, nil
}

func decodeStreamableHTTP(m map[string]any) (StreamableHTTPConfig, error) {
	c := StreamableHTTPConfig{Transport: "streamable-http"}
	if v, ok := m["serverName"].(string); ok {
		c.ServerName = v
	}
	if v, ok := m["url"].(string); ok {
		c.URL = v
	}
	if v, ok := m["headers"].(map[string]any); ok {
		c.Headers = make(map[string]string, len(v))
		for k, val := range v {
			s, ok := val.(string)
			if !ok {
				return c, fmt.Errorf("streamable-http.headers.%s must be a string", k)
			}
			c.Headers[k] = s
		}
	}
	c.ToolCallTimeoutMs = decodeInt(m, "toolCallTimeoutMs")
	if v, ok := m["failOnStartupError"].(bool); ok {
		c.FailOnStartupError = v
	}
	if rc, ok := m["reconnect"].(map[string]any); ok {
		decoded := decodeReconnect(rc)
		c.Reconnect = &decoded
	}
	return c, nil
}

func decodeReconnect(m map[string]any) ReconnectConfig {
	var rc ReconnectConfig
	if v, ok := m["enabled"].(bool); ok {
		rc.Enabled = &v
	}
	if v := decodeInt(m, "initialDelayMs"); v != 0 {
		v2 := v
		rc.InitialDelayMs = &v2
	}
	if v := decodeInt(m, "maxDelayMs"); v != 0 {
		v2 := v
		rc.MaxDelayMs = &v2
	}
	if v := decodeInt(m, "maxAttempts"); v != 0 {
		v2 := v
		rc.MaxAttempts = &v2
	}
	return rc
}

// decodeInt accepts YAML's three common number shapes (int / int64 /
// float64). Returns 0 when missing. CLAUDE.md §4: cold-start Load via
// yaml.v3 keeps ints as int, but the JSON wire path emits float64; both
// are equally valid here.
func decodeInt(m map[string]any, key string) int {
	if v, ok := m[key].(int); ok {
		return v
	}
	if v, ok := m[key].(int64); ok {
		return int(v)
	}
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

func init() { loader.Register(PluginName, Plugin()) }

// --- Plugin entrypoint -----------------------------------------------

// Plugin returns the cordis plugin factory. Step 1 only validates config
// and reserves the serverName namespace; the supervisor lives in
// connection.go (Step 2).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, rawConfig any) error {
	cfg, err := ParseConfig(rawConfig, "mcp-client")
	if err != nil {
		return err
	}
	dispose, _, err := mount(ctx, cfg, nil)
	if err != nil {
		return err
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

// Mount starts one MCP client outside cordis.yml (the ACP agent mounts
// the servers a session/new names). visibleTo narrows the server's tools
// to some agents (nil: every agent). It waits for the initial connection
// (at most wait) and fails when that connection fails; the returned
// disposer stops the client and unregisters its tools.
func Mount(ctx *cordis.Context, cfg Config, visibleTo func(agentID string) bool, wait time.Duration) (func(), error) {
	fillDefaults(&cfg)
	switch {
	case cfg.Stdio != nil:
		if err := validateStdio(*cfg.Stdio, "mcp-client"); err != nil {
			return nil, err
		}
	case cfg.StreamableHTTP != nil:
		if err := validateStreamableHTTP(*cfg.StreamableHTTP, "mcp-client"); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("mcp-client: no transport configured")
	}
	dispose, ready, err := mount(ctx, cfg, visibleTo)
	if err != nil {
		return nil, err
	}
	select {
	case outcome := <-ready:
		if outcome.Err != nil {
			dispose()
			return nil, fmt.Errorf("mcp-client(%s): %w", cfg.activeServerName(), outcome.Err)
		}
	case <-time.After(wait):
		dispose()
		return nil, fmt.Errorf("mcp-client(%s): no connection within %s", cfg.activeServerName(), wait)
	}
	return dispose, nil
}

// mount wires one client: name reservation, supervisor, resources and
// the instructions section. ready reports the initial connection.
func mount(ctx *cordis.Context, cfg Config, visibleTo func(string) bool) (func(), <-chan supervisorOutcome, error) {
	if _, ok := ctx.Get("tools"); !ok {
		return nil, nil, fmt.Errorf("mcp-client: tools service missing")
	}
	rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return nil, nil, fmt.Errorf("mcp-client: tools service is not *tools.ToolRuntime")
	}

	instanceID := fmt.Sprintf("instance-%p-%d", ctx, instanceSeq.Add(1))
	scope := ctx
	serverName := cfg.activeServerName()
	if err := reserveServerName(scope, serverName, instanceID); err != nil {
		return nil, nil, err
	}

	policy, err := ResolveReconnectPolicy(cfg.activeReconnect(), "mcp-client")
	if err != nil {
		releaseServerName(scope, serverName, instanceID)
		return nil, nil, err
	}

	logger := ctx.Logger()
	supCfg := supervisorConfig{
		ServerName:  serverName,
		ToolTimeout: durationFromMs(cfg.activeToolTimeoutMs()),
		FailOnStart: cfg.activeFailOnStart(),
		Policy:      policy,
		Logger:      logger,
		VisibleTo:   visibleTo,
	}

	sup := newSupervisor(supCfg, nil)
	sup.setBuildTransport(func(ctx context.Context) (Transport, error) {
		return buildTransport(ctx, cfg)
	})
	// Register the Step-3 syncTools closure as the supervisor's
	// registrationFn. The supervisor calls it inside the syncQueue so
	// dispose-prev / register-next never interleave.
	sup.register = func(ctx context.Context, gen *generation) error {
		return syncTools(ctx, gen, rt, supCfg, logger)
	}
	// Drop-all callback (called when reconnect budget is exhausted):
	// unregister every tool the generation currently owns.
	sup.setDropAllFn(func() {
		gen := sup.current.Load()
		if gen == nil {
			return
		}
		gen.toolsMu.Lock()
		defer gen.toolsMu.Unlock()
		for name, dispose := range gen.toolsByName {
			dispose()
			delete(gen.toolsByName, name)
		}
	})

	// Install the tool-list-changed notification handler. Each
	// generation installs it via setNotifyHandler; here we expose the
	// enqueueSync closure that the supervisor will use.
	sup.notifyEnqueueFn = func(gen *generation) func() {
		return func() {
			// Re-enqueue a sync for the live generation. If the
			// generation has lost currency (disposed / replaced),
			// enqueueSync silently no-ops.
			sup.enqueueSync(context.Background(), gen)
		}
	}

	// Disposal: release the namespace, dispose the supervisor (stops
	// reconnect, closes live transport, unregisters tools), then the
	// resource provider and the prompt section.
	var cleanups []func()
	var once sync.Once
	dispose := func() {
		once.Do(func() {
			releaseServerName(scope, serverName, instanceID)
			mountedInventory.Delete(instanceID)
			sup.Dispose()
			for i := len(cleanups) - 1; i >= 0; i-- {
				cleanups[i]()
			}
		})
	}

	// Resource access (dsh registerServerContext → mcpResources.register)
	// and the server's instructions as the `mcp:<server>` prompt section.
	if res, ok := cordis.GetAs[*mcpresources.Runtime](ctx, mcpresources.ServiceName); ok {
		unregister, rerr := res.Register(serverName, resourceProvider{sup: sup})
		if rerr != nil {
			logger.Warn("mcp-client: resource registration failed", "server", serverName, "err", rerr)
		} else {
			cleanups = append(cleanups, unregister)
		}
	}
	if sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt"); ok {
		removeSection, serr := sp.Section("mcp:"+serverName, func(agentID string) string {
			if visibleTo != nil && !visibleTo(agentID) {
				return ""
			}
			return sup.Instructions()
		})
		if serr != nil {
			dispose()
			return nil, nil, serr
		}
		cleanups = append(cleanups, removeSection)
	}

	mountedInventory.Store(instanceID, inventoryEntry{root: ctx.Root(), transport: cfg.TransportKind(), sup: sup})
	ready := sup.Start(context.Background(), sup.buildTransport)
	out := make(chan supervisorOutcome, 1)
	go func() {
		outcome := <-ready
		if outcome.Err != nil && cfg.activeFailOnStart() {
			logger.Error("mcp-client: initial connection failed; failOnStartupError=true",
				"server", serverName, "err", outcome.Err)
		}
		out <- outcome
	}()

	logger.Info("mcp-client: plugin activated",
		"server", serverName,
		"transport", cfg.TransportKind(),
		"toolTimeoutMs", cfg.activeToolTimeoutMs(),
		"failOnStartup", cfg.activeFailOnStart(),
	)
	return dispose, out, nil
}

// instanceSeq distinguishes clients mounted on the same ctx (Mount).
var instanceSeq atomic.Int64

// buildTransport creates the live transport for one plugin instance
// based on the resolved Config. Step 3 routes stdio vs
// streamable-http; the implementation in transport.go + transport_http.go.
func buildTransport(ctx context.Context, cfg Config) (Transport, error) {
	switch cfg.TransportKind() {
	case "stdio":
		c := *cfg.Stdio
		args := c.Args
		if args == nil {
			args = []string{}
		}
		return NewStdioTransport(c.Command, args, c.Env, c.Cwd)
	case "streamable-http":
		c := *cfg.StreamableHTTP
		return NewStreamableHTTPTransport(c.URL, c.Headers)
	}
	return nil, fmt.Errorf("mcp-client: unknown transport kind %q", cfg.TransportKind())
}

// durationFromMs converts an int millisecond count to time.Duration.
// Zero or negative input returns 0 (caller must validate upstream).
func durationFromMs(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}
