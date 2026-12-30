// Settings section for the shell executor (dsh 0.1.7: the volatile
// LocalBashExecutor Config — cwd / timeoutMs / maxTimeoutMs /
// maxOutputBytes / maxSpillBytes / graceMs — edited as the form of the
// composed executor's profile entry).
//
// dsh composes exactly one shell executor per platform and keys its
// settings by that profile entry id: `bash-sandbox` off Windows,
// `pwsh-sandbox` on Windows. The Web "Shell" page (ui-settings-shell)
// binds whichever of the two the Host serves. go-harness runs one
// runtime for both tools, so the section follows the runtime's shell:
// `pwsh-sandbox` when it is PowerShell, `bash-sandbox` otherwise. A
// section stored under the pre-0.1.7 `shell` namespace is imported once.
//
// Every command reads the live section (LocalRuntime.Live), so a write
// applies to the next command without a restart; cordis.yml supplies the
// base values.

package shell

import (
	"fmt"

	"gocordis/cordis"

	"go-harness/core/settings"
)

// Settings entry ids (dsh profile entries of the shell executors).
const (
	BashSettingsNamespace = "bash-sandbox"
	PwshSettingsNamespace = "pwsh-sandbox"
	// formerSettingsNamespace is the pre-0.1.7 section name.
	formerSettingsNamespace = "shell"
)

// SettingsNamespaceFor returns the entry id for a runtime shell.
func SettingsNamespaceFor(s ShellSpec) string {
	if s.Kind == ShellPwsh {
		return PwshSettingsNamespace
	}
	return BashSettingsNamespace
}

// installSettings registers the executor section when the settings
// service is mounted and points the runtime's live reads at it. A
// missing settings service leaves the runtime on its cordis.yml values.
func installSettings(ctx *cordis.Context, rt *LocalRuntime, shell ShellSpec) error {
	svc, ok := cordis.GetAs[*settings.Service](ctx, "settings")
	if !ok {
		return nil
	}
	ns := SettingsNamespaceFor(shell)
	base := map[string]any{
		"cwd":            rt.Cwd,
		"timeoutMs":      rt.DefaultTimeout.Milliseconds(),
		"maxTimeoutMs":   DefaultMaxTimeoutMs,
		"maxOutputBytes": int64(rt.MaxOutputBytes),
		"maxSpillBytes":  rt.MaxSpillBytes,
		"graceMs":        rt.DefaultGrace.Milliseconds(),
	}
	scope, err := svc.Register(ctx, ns, settings.RegisterOptions{
		Base:    base,
		Applies: "live",
		// Schema must round-trip through the browser
		// SettingsSchemaService.rehydrate (CLAUDE.md §2); per-field
		// validation runs through validateShellSettings.
		Schema:   settings.AnySettingsSchema(),
		Validate: validateShellSettings,
	})
	if err != nil {
		return fmt.Errorf("shell: settings: %w", err)
	}
	if _, err := svc.ImportRenamed(ns, formerSettingsNamespace); err != nil {
		ctx.Logger().Warn("shell: could not import the legacy shell settings section", "ns", ns, "error", err.Error())
	}
	rt.Live = func() LiveConfig { return liveFrom(scope.Get()) }
	return nil
}

// liveFrom decodes a resolved section (JSON writes carry float64, YAML
// loads carry int — CLAUDE.md §4).
func liveFrom(v map[string]any) LiveConfig {
	var c LiveConfig
	if s, ok := v["cwd"].(string); ok {
		c.Cwd = s
	}
	c.TimeoutMs, _ = positiveInt(v["timeoutMs"])
	c.MaxTimeoutMs, _ = positiveInt(v["maxTimeoutMs"])
	if n, ok := positiveInt(v["maxOutputBytes"]); ok {
		c.MaxOutputBytes = int(n)
	}
	c.MaxSpillBytes, _ = positiveInt(v["maxSpillBytes"])
	c.GraceMs, _ = positiveInt(v["graceMs"])
	return c
}

func positiveInt(raw any) (int64, bool) {
	var n int64
	switch x := raw.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case int32:
		n = int64(x)
	case float64:
		if x != float64(int64(x)) {
			return 0, false
		}
		n = int64(x)
	case float32:
		n = int64(x)
	default:
		return 0, false
	}
	return n, n > 0
}

// validateShellSettings rejects a section the executor could not run
// with (dsh assertServiceableBashConfig): every budget is a positive
// integer; cwd is a string.
func validateShellSettings(v map[string]any) error {
	if v == nil {
		return fmt.Errorf("shell: settings section is empty")
	}
	if raw, ok := v["cwd"]; ok && raw != nil {
		if _, ok := raw.(string); !ok {
			return fmt.Errorf("shell: cwd must be a string")
		}
	}
	for _, k := range []string{"timeoutMs", "maxTimeoutMs", "maxOutputBytes", "maxSpillBytes", "graceMs"} {
		raw, present := v[k]
		if !present || raw == nil {
			continue
		}
		if _, ok := positiveInt(raw); !ok {
			return fmt.Errorf("shell: %s must be a positive integer", k)
		}
	}
	return nil
}
