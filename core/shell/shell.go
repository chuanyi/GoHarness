package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox"
	"go-harness/core/sandbox-policy"
	"go-harness/util/losslessjson"
)

// Default tool timeout (matches the Phase 2c-2 default).
const DefaultTimeout = 30 * time.Second

func init() { loader.Register("shell", Plugin()) }

// Plugin provides the shell runtime service (LocalRuntime wrapped in
// ShellExec) and the SharedDispatch helpers (RunShellTool / ResultToValue
// / ShellEncodingPrefix) consumed by tool-registration plugins. Tool
// registration itself is no longer done here — bash-sandbox /
// pwsh-sandbox plugins register the bash / pwsh tools against this
// runtime (Phase 12 split).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "shell",
		Inject: []string{"tools"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg := resolveConfig(config)
			logger := ctx.Logger().With("plugin", "shell")

			available := DetectAvailableShells()
			shell, err := ResolveShell(cfg.defaultShell, available)
			if err != nil {
				logger.Warn("shell: requested defaultShell unavailable, falling back",
					"requested", cfg.defaultShell, "available", available)
				if len(available) == 0 {
					return fmt.Errorf("shell: no shells detected on host")
				}
				shell = available[0]
			}

			rt := NewLocalRuntime(cfg.cwd, logger)
			if cfg.timeoutMs > 0 {
				rt.DefaultTimeout = time.Duration(cfg.timeoutMs) * time.Millisecond
			}
			if cfg.spillMaxBytes > 0 {
				rt.MaxSpillBytes = cfg.spillMaxBytes
			}
			if len(cfg.scrubPatterns) > 0 {
				rt.ScrubPatterns = cfg.scrubPatterns
			}

			se := ShellExec{Runtime: rt, Shell: shell, Cwd: rt.Cwd}
			if _, err := ctx.Provide("shell", &se, nil); err != nil {
				return err
			}
			if err := installSettings(ctx, rt, shell); err != nil {
				return err
			}
			logger.Info("shell runtime ready",
				"shell", shell.Name, "cwd", rt.Cwd)
			return nil
		},
	}
}

type pluginConfig struct {
	defaultShell  string
	cwd           string
	timeoutMs     int64
	spillMaxBytes int64
	scrubPatterns []string
}

func resolveConfig(config any) pluginConfig {
	cfg := pluginConfig{
		cwd:       ".",
		timeoutMs: int64(DefaultTimeout / time.Millisecond),
	}
	m, ok := config.(map[string]any)
	if !ok {
		return cfg
	}
	if s, ok := m["defaultShell"].(string); ok && s != "" {
		cfg.defaultShell = s
	} else if s, ok := m["shell"].(string); ok && s != "" {
		// Back-compat with the Phase 2c-2 `shell: <name>` key.
		cfg.defaultShell = s
	}
	if d, ok := m["cwd"].(string); ok && d != "" {
		cfg.cwd = d
	}
	if d, ok := m["timeoutMs"].(int); ok && d > 0 {
		cfg.timeoutMs = int64(d)
	} else if d, ok := m["timeoutMs"].(int64); ok && d > 0 {
		cfg.timeoutMs = d
	} else if d, ok := m["timeoutMs"].(float64); ok && d > 0 {
		cfg.timeoutMs = int64(d)
	}
	if d, ok := m["spillMaxBytes"].(int64); ok && d > 0 {
		cfg.spillMaxBytes = int64(d)
	} else if d, ok := m["spillMaxBytes"].(int); ok && d > 0 {
		cfg.spillMaxBytes = int64(d)
	} else if d, ok := m["spillMaxBytes"].(float64); ok && d > 0 {
		cfg.spillMaxBytes = int64(d)
	}
	if raw, ok := m["scrubPatterns"].([]any); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok && s != "" {
				cfg.scrubPatterns = append(cfg.scrubPatterns, s)
			}
		}
	}
	// workspace 必须绝对化（confine 的 workspaceRoot 契约）。
	if abs, err := filepath.Abs(cfg.cwd); err == nil {
		cfg.cwd = abs
	}
	return cfg
}

// ShellEncodingPrefix returns a per-shell snippet prepended to the
// user command so the child process emits UTF-8 on its captured
// stdout/stderr pipes (Go's os/exec reads them as bytes; the web
// frontend assumes UTF-8). On Windows, cmd.exe uses `chcp 65001`,
// pwsh uses the [Console]::OutputEncoding + $OutputEncoding pair
// (PwshEncodingPrefix); bash/sh default to UTF-8 on modern systems so
// they need no command-level prefix — but bash invoking Windows PE
// builtins (`where.exe`, `taskkill.exe`, etc.) still emits OEM-codepage
// bytes; that case is handled by OutputCollector's decode fallback,
// not here. Returns "" when no prefix is required.
func ShellEncodingPrefix(s ShellSpec) string {
	switch s.Kind {
	case ShellCmd:
		return "chcp 65001 >nul && "
	case ShellPwsh:
		return PwshEncodingPrefix()
	}
	return ""
}

// RunShellTool dispatches one shell tool call: danger-full-access
// runs the plain executor; read-only/workspace-write go through the
// confinement seam (dsh bash-sandbox). SANDBOX_UNAVAILABLE fails
// closed (dsh contract). Exported so tool-registration plugins
// (bash-sandbox, pwsh-sandbox) can share one implementation.
func RunShellTool(ctx context.Context, se ShellExec, policy *sandboxpolicy.Policy,
	command, mode string, timeout time.Duration) (Result, error) {
	argv := se.Shell.Argv(command)
	if mode != sandboxpolicy.ModeDangerFullAccess {
		if policy == nil {
			return Result{}, &sandbox.UnavailableError{Mode: mode}
		}
		resp, err := policy.Confine(sandbox.ConfineRequest{
			Argv:      argv,
			Mode:      mode,
			Workspace: se.Cwd,
		})
		if err != nil {
			return Result{}, err
		}
		argv = resp.Wrapped
	}
	return se.Runtime.Run(ctx, argv, RunOptions{Timeout: timeout})
}

// ResultToValue serializes a Result for tool output (losslessjson-friendly).
func ResultToValue(r Result) losslessjson.Value {
	bs, _ := json.Marshal(map[string]any{
		"exitCode":  r.ExitCode,
		"signal":    r.Signal,
		"timedOut":  r.TimedOut,
		"aborted":   r.Aborted,
		"timeoutMs": r.TimeoutMs,
		"stdout": map[string]any{
			"text":      r.Stdout.Text,
			"truncated": r.Stdout.Truncated,
			"spillPath": r.Stdout.SpillPath,
		},
		"stderr": map[string]any{
			"text":      r.Stderr.Text,
			"truncated": r.Stderr.Truncated,
			"spillPath": r.Stderr.SpillPath,
		},
	})
	return losslessjson.MustUnmarshal(bs)
}

// ValueToResult is the inverse of ResultToValue.
func ValueToResult(v losslessjson.Value) (Result, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return Result{}, false
	}
	res := Result{}
	// Numbers arrive as json.Number from losslessjson (and int/float64
	// from in-process maps); an earlier int-only decode rendered every
	// exit as 0.
	if x, ok := numberOf(m["exitCode"]); ok {
		res.ExitCode = int(x)
	}
	if x, ok := m["signal"].(string); ok {
		res.Signal = x
	}
	if x, ok := m["timedOut"].(bool); ok {
		res.TimedOut = x
	}
	if x, ok := m["aborted"].(bool); ok {
		res.Aborted = x
	}
	if x, ok := numberOf(m["timeoutMs"]); ok {
		res.TimeoutMs = x
	}
	if x, ok := m["stdout"].(map[string]any); ok {
		res.Stdout = collectedFromMap(x)
	}
	if x, ok := m["stderr"].(map[string]any); ok {
		res.Stderr = collectedFromMap(x)
	}
	return res, true
}

func collectedFromMap(m map[string]any) CollectedOutput {
	co := CollectedOutput{}
	if x, ok := m["text"].(string); ok {
		co.Text = x
	}
	if x, ok := m["truncated"].(bool); ok {
		co.Truncated = x
	}
	if x, ok := m["spillPath"].(string); ok {
		co.SpillPath = x
	}
	return co
}

// render helpers (kept here so pwsh-sandbox / bash-sandbox can share
// the same error-rendering shape).
