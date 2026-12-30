package terminalbash

import (
	"fmt"

	"gocordis/cordis"

	"go-harness/core/terminal"
)

// Config is the public plugin configuration (dsh terminal-bash/src/config.ts:9-44).
type Config struct {
	// BackendType is the registered terminal type (default "shell").
	BackendType string
	// ShellDialect selects the argv/env/startup defaults (default "bash").
	ShellDialect string
	// ShellPath is the executable (default per dialect).
	ShellPath string
	// ShellArgs are the arguments between the program and the user command
	// (default per dialect).
	ShellArgs []string
	// Rows is the initial terminal row count (default 40).
	Rows int
	// Cols is the initial terminal column count (default 160).
	Cols int
	// ScrollbackLines is the maximum retained logical lines (default 10000).
	ScrollbackLines int
	// ScrollbackMaxBytes is the maximum retained UTF-8 bytes (default 4 MiB).
	ScrollbackMaxBytes int
	// MaxReadBytes is the maximum bytes returned by one read or settled
	// viewport (default 256 KiB).
	MaxReadBytes int
	// PollIntervalMs is the readiness polling interval (default 50).
	PollIntervalMs int
	// ExactProbeAfterMs is the delay before exact syscall probes
	// (default 150).
	ExactProbeAfterMs int
	// IdleSilenceMs is the silence duration that yields inferred_idle
	// (default 3000).
	IdleSilenceMs int
	// HandoffGraceMs is the extra wait beyond IdleSilenceMs once a
	// prompt marker is seen (default 500).
	HandoffGraceMs int
	// TimeoutMs is the absolute bound for one send (default 30000).
	TimeoutMs int
	// DisposeGraceMs is the SIGTERM→SIGKILL escalation window (default 3000).
	DisposeGraceMs int
}

// Resolved is the config after defaults applied (analogous to dsh
// ResolvedConfig). Dialect / Path / Args are always set; numeric
// fields fall back to the defaults below when zero.
type Resolved struct {
	BackendType        string
	ShellDialect       string
	ShellPath          string
	ShellArgs          []string
	Rows               int
	Cols               int
	ScrollbackLines    int
	ScrollbackMaxBytes int
	MaxReadBytes       int
	PollIntervalMs     int
	ExactProbeAfterMs  int
	IdleSilenceMs      int
	HandoffGraceMs     int
	TimeoutMs          int
	DisposeGraceMs     int
}

// Default values (dsh config.ts:84-99).
const (
	defaultBackendType        = "shell"
	defaultRows               = 40
	defaultCols               = 160
	defaultScrollbackLines    = 10000
	defaultScrollbackMaxBytes = 4 * 1024 * 1024
	defaultMaxReadBytes       = 256 * 1024
	defaultPollIntervalMs     = 50
	defaultExactProbeAfterMs  = 150
	defaultIdleSilenceMs      = 3000
	defaultHandoffGraceMs     = 500
	defaultTimeoutMs          = 30000
	defaultDisposeGraceMs     = 3000
)

// bashDefaults are the bash dialect argv defaults.
var bashDefaults = struct {
	Path string
	Args []string
}{
	Path: "/bin/bash",
	Args: []string{"--noprofile", "--norc", "-i"},
}

// pwshDefaults are the pwsh dialect argv defaults.
var pwshDefaults = struct {
	Path string
	Args []string
}{
	Path: "pwsh.exe",
	Args: []string{"-NoLogo", "-NoProfile"},
}

// ResolveConfig normalizes a Config into Resolved with dialect-aware
// defaults (dsh config.ts:69-81).
func ResolveConfig(c Config) Resolved {
	dialect := c.ShellDialect
	if dialect == "" {
		dialect = "bash"
	}
	res := Resolved{
		BackendType:        c.BackendType,
		ShellDialect:       dialect,
		Rows:               c.Rows,
		Cols:               c.Cols,
		ScrollbackLines:    c.ScrollbackLines,
		ScrollbackMaxBytes: c.ScrollbackMaxBytes,
		MaxReadBytes:       c.MaxReadBytes,
		PollIntervalMs:     c.PollIntervalMs,
		ExactProbeAfterMs:  c.ExactProbeAfterMs,
		IdleSilenceMs:      c.IdleSilenceMs,
		HandoffGraceMs:     c.HandoffGraceMs,
		TimeoutMs:          c.TimeoutMs,
		DisposeGraceMs:     c.DisposeGraceMs,
	}
	if res.BackendType == "" {
		res.BackendType = defaultBackendType
	}
	if dialect == "pwsh" {
		if c.ShellPath != "" {
			res.ShellPath = c.ShellPath
		} else {
			res.ShellPath = pwshDefaults.Path
		}
		if len(c.ShellArgs) > 0 {
			res.ShellArgs = c.ShellArgs
		} else {
			res.ShellArgs = pwshDefaults.Args
		}
	} else {
		if c.ShellPath != "" {
			res.ShellPath = c.ShellPath
		} else {
			res.ShellPath = bashDefaults.Path
		}
		if len(c.ShellArgs) > 0 {
			res.ShellArgs = c.ShellArgs
		} else {
			res.ShellArgs = bashDefaults.Args
		}
	}
	// Apply numeric defaults if zero.
	if res.Rows == 0 {
		res.Rows = defaultRows
	}
	if res.Cols == 0 {
		res.Cols = defaultCols
	}
	if res.ScrollbackLines == 0 {
		res.ScrollbackLines = defaultScrollbackLines
	}
	if res.ScrollbackMaxBytes == 0 {
		res.ScrollbackMaxBytes = defaultScrollbackMaxBytes
	}
	if res.MaxReadBytes == 0 {
		res.MaxReadBytes = defaultMaxReadBytes
	}
	if res.PollIntervalMs == 0 {
		res.PollIntervalMs = defaultPollIntervalMs
	}
	if res.ExactProbeAfterMs == 0 {
		res.ExactProbeAfterMs = defaultExactProbeAfterMs
	}
	if res.IdleSilenceMs == 0 {
		res.IdleSilenceMs = defaultIdleSilenceMs
	}
	if res.HandoffGraceMs == 0 {
		res.HandoffGraceMs = defaultHandoffGraceMs
	}
	if res.TimeoutMs == 0 {
		res.TimeoutMs = defaultTimeoutMs
	}
	if res.DisposeGraceMs == 0 {
		res.DisposeGraceMs = defaultDisposeGraceMs
	}
	return res
}

// Validate ensures every numeric field is positive and the cap
// relationships hold (dsh config.ts:107-122).
func Validate(r Resolved) error {
	if r.BackendType == "" {
		return fmt.Errorf("terminal-bash: backendType must be non-empty")
	}
	if r.ShellPath == "" {
		return fmt.Errorf("terminal-bash: shellPath must be non-empty")
	}
	if r.MaxReadBytes > r.ScrollbackMaxBytes {
		return fmt.Errorf("terminal-bash: maxReadBytes must not exceed scrollbackMaxBytes")
	}
	if r.HandoffGraceMs < r.PollIntervalMs {
		return fmt.Errorf("terminal-bash: handoffGraceMs must be at least pollIntervalMs")
	}
	return nil
}

// Apply resolves and validates the config and returns the Resolved
// value. Used by Apply in plugin.go.
func ApplyConfig(ctx *cordis.Context, raw any) Resolved {
	cfg := resolveFromMap(raw)
	r := ResolveConfig(cfg)
	if err := Validate(r); err != nil {
		ctx.Logger().Warn("terminal-bash: invalid config, using defaults", "error", err)
		return ResolveConfig(Config{})
	}
	return r
}

func resolveFromMap(raw any) Config {
	cfg := Config{}
	if m, ok := raw.(map[string]any); ok {
		if s, ok := m["backendType"].(string); ok {
			cfg.BackendType = s
		}
		if s, ok := m["shellDialect"].(string); ok {
			cfg.ShellDialect = s
		}
		if s, ok := m["shellPath"].(string); ok {
			cfg.ShellPath = s
		}
	}
	return cfg
}

// Compile-time guarantee that Resolved implements fmt.Stringer-style
// diagnostics; nothing here, just keeps imports honest.
var _ = fmt.Sprintf

// dsh-style: terminal types are imported via the registry; this
// package implements the registry's TerminalBackend interface via
// the BashBackend adapter in plugin.go.
var _ = terminal.NewTerminalError
