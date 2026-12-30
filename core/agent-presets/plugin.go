package agentpresets

import (
	"fmt"
	"os"
	"path/filepath"

	"gocordis/cordis"
	"gocordis/loader"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "agent-presets"

// Plugin mounts the agent-presets service on the cordis context.
// Inject: agents (we read AgentRegistry for the default-preset
// advisory listener — Phase 1 keeps the listener as a no-op stub).
// sessions / settings / typertGateway are pulled via GetAs at Apply
// time when present.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:  LoaderName,
		Apply: apply,
	}
}

func init() { loader.Register(LoaderName, Plugin()) }

func apply(ctx *cordis.Context, cfg any) error {
	conf := resolveConfig(cfg)

	// A project cannot supply TrustSystem presets to a booted host.
	dir, hosted := cordis.GetAs[string](ctx, "configDir")
	shipped := filepath.Join(dir, "core", "agent-presets", "presets")
	if !hosted {
		cwd, _ := os.Getwd()
		shipped = shippedPresetRoot(cwd)
	}
	var roots []PresetRoot
	if conf.IncludeShippedRoot {
		roots = append(roots, PresetRoot{Path: shipped, Trust: TrustSystem})
	}
	if conf.IncludeUserRoot {
		home, _ := os.UserHomeDir()
		roots = append(roots, PresetRoot{
			Path:  filepath.Join(home, UserPresetDir),
			Trust: TrustUser,
		})
	}

	presets, err := discover(roots)
	if err != nil {
		return fmt.Errorf("agent-presets: discover: %w", err)
	}

	svc := newService(ctx, conf, presets)
	if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
		return err
	}

	// Install settings slice (the "default" preset). The settings
	// service is optional — absent registry degrades to no
	// user-overridable default.
	installSettingsIfPresent(ctx, svc)

	// Phase 1: subscribe to agent/created for the advisory
	// "agent joined without preset" warning (no veto; advisory only).
	subscribeAdvisoryIfPresent(ctx, svc)

	return nil
}

// resolveConfig decodes the loader config map.
func resolveConfig(cfg any) Config {
	c := DefaultConfig()
	if m, ok := cfg.(map[string]any); ok {
		if v, ok := m["default"].(string); ok && v != "" {
			c.Default = v
		}
		if v, ok := m["includeShippedRoot"].(bool); ok {
			c.IncludeShippedRoot = v
		}
		if v, ok := m["includeUserRoot"].(bool); ok {
			c.IncludeUserRoot = v
		}
	}
	return c
}

// UserPresetDir is the dsh user-preset root (~/.agent-presets/).
const UserPresetDir = ".agent-presets"
