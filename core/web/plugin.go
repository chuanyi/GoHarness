package web

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	settingssvc "go-harness/core/settings"
)

// SettingsNamespace is the namespace that exposes the seam's
// provider-selection switch to the official settings UI (dsh
// `web.searchProvider` / `web.fetchProvider`). Plugin-owned: the
// web seam registers it itself, settings-controller's wireNamespaces
// loop tolerates the duplicate.
const SettingsNamespace = "web"

// init registers the seam under the cordis loader registry; boot/register.go
// blank-imports this package so the loader picks up the registration at
// process start. Mirrors core/todo/plugin.go's init pattern.
func init() { loader.Register("web", Plugin()) }

// Plugin provides the "web" service (dsh WebRuntime extends Service).
// The Inject list now declares ["settings"] because the seam owns the
// `web` settings namespace; without it the registration step below
// could race the settings-file plugin's Apply (CLAUDE.md §1 row 1).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "web",
		Inject: []string{"settings"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveLoaderConfig(config)
			if err != nil {
				return err
			}
			rt, err := NewWebRuntime(cfg)
			if err != nil {
				return fmt.Errorf("web: build runtime: %w", err)
			}
			if _, err = ctx.Provide("web", rt, nil); err != nil {
				return fmt.Errorf("web: provide runtime: %w", err)
			}
			// Register the `web` settings namespace and wire a watcher
			// so the runtime's configured-id fields stay in lock-step
			// with what the user wrote via settings.mutate. The cold
			// seed below is what makes frame zero consistent — without
			// it, the runtime keeps the env-derived default until the
			// first Watch fires, so a user who already persisted a
			// non-default `searchProvider` to settings.yaml would briefly
			// route through the env default on the first Search after boot.
			settingsSvc, ok := cordis.GetAs[*settingssvc.Service](ctx, "settings")
			if !ok {
				return fmt.Errorf("web: settings service missing")
			}
			scope, err := settingsSvc.Register(ctx, SettingsNamespace, settingssvc.RegisterOptions{
				Defaults: map[string]any{
					"searchProvider": "deepseek-official",
					"fetchProvider":  "http",
				},
				Applies:  "live",
				Schema:   webSettingsSchema(),
				Validate: validateWebSettings,
			})
			if err != nil {
				return fmt.Errorf("web: register settings: %w", err)
			}
			applyToRuntime(rt, scope.Get())
			if scope != nil {
				scope.Watch(func(next, _ map[string]any) {
					applyToRuntime(rt, next)
				})
			}
			return nil
		},
	}
}

// applyToRuntime seeds the runtime's configured-id fields from a
// settings snapshot. Called once at Apply with scope.Get() and on
// every subsequent Watch.
func applyToRuntime(rt *WebRuntime, section map[string]any) {
	if section == nil {
		return
	}
	if v, ok := section["searchProvider"].(string); ok {
		rt.SetSearchProvider(v)
	}
	if v, ok := section["fetchProvider"].(string); ok {
		rt.SetFetchProvider(v)
	}
	if v, ok := section["downloadProvider"].(string); ok {
		rt.SetDownloadProvider(v)
	}
}

// resolveLoaderConfig decodes the optional cordis.yml config map for
// the seam plugin. These values become the registration defaults for
// the `web` settings namespace, so a user can override them through
// the settings UI without changing cordis.yml.
func resolveLoaderConfig(config any) (RuntimeConfig, error) {
	cfg := RuntimeConfig{}
	m, ok := config.(map[string]any)
	if !ok || m == nil {
		return cfg, nil
	}
	if v, ok := m["searchProvider"].(string); ok {
		cfg.SearchProvider = v
	}
	if v, ok := m["fetchProvider"].(string); ok {
		cfg.FetchProvider = v
	}
	if v, ok := m["downloadProvider"].(string); ok {
		cfg.DownloadProvider = v
	}
	return cfg, nil
}

// Of returns the web seam from a context, if the runtime is mounted.
func Of(ctx *cordis.Context) (*WebRuntime, bool) {
	return cordis.GetAs[*WebRuntime](ctx, "web")
}

// webSettingsSchema is the schemastery wire shape for the `web`
// namespace. searchProvider is a union of registered provider ids so
// the frontend can render a `<select>` dropdown directly from
// `refs[*].value` (mirrors permissionSettingsSchema in
// host/typert/controllers/settings-controller/plugin.go). fetchProvider
// is a free string because the only fetch provider today is `http`
// and adding consts for a one-of-one picker is not worth the schema
// surface.
//
// IMPORTANT: every wire namespace MUST have a `type` field —
// schemastery's Schema.resolve throws `unsupported type "undefined"`
// for `{type:"any"}-style envelopes that lose their type through a
// future refactor (CLAUDE.md §2). The union-of-const shape satisfies
// that rule.
func webSettingsSchema() map[string]any {
	consts := []any{
		map[string]any{"type": "const", "value": "deepseek-official", "meta": map[string]any{"description": "DeepSeek"}},
	}
	uids := []any{3}
	return map[string]any{
		"uid": 1,
		"refs": map[string]any{
			"1": map[string]any{"type": "object", "dict": map[string]any{"searchProvider": 2, "fetchProvider": 5}},
			"2": map[string]any{"type": "union", "list": uids},
			"3": consts[0],
			"5": map[string]any{"type": "string"},
		},
	}
}

// validateWebSettings rejects structurally invalid sections at
// registration and write time. The enum mirrors webSettingsSchema; an
// unknown search provider id surfaces at boot rather than at first
// search so the failure is obvious in the deploy log.
func validateWebSettings(value map[string]any) error {
	if value == nil {
		return nil
	}
	if v, ok := value["searchProvider"]; ok {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("web: searchProvider must be a string")
		}
		switch s {
		case "deepseek-official":
		default:
			return fmt.Errorf("web: searchProvider %q is not a registered provider id (want deepseek-official)", s)
		}
	}
	if v, ok := value["fetchProvider"]; ok {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("web: fetchProvider must be a string")
		}
		if s == "" {
			return fmt.Errorf("web: fetchProvider must not be empty")
		}
	}
	return nil
}
