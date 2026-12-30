package toolweb

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/fs"
	"go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/core/web"
)

// init registers the tool-web plugin; boot/register.go blank-imports.
func init() { loader.Register("tool-web", Plugin()) }

// Plugin mounts the model-facing web_search, web_fetch, and web_download
// tools onto the tools runtime and the system prompt. Inject declares
// the dependencies each tool's Apply step needs:
//   - "tools"            — tool registration runtime
//   - "web"              — provider seam (search/fetch/download)
//   - "systemPrompt"     — for per-tool prompt sections
//   - "fs"               — workspace-rooted path resolution (download only)
//
// "fs" is added unconditionally (rather than gated by cfg.Download) so
// the inject list is stable across config toggles. The download apply
// itself is a no-op when cfg.Download is false.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-web",
		Inject: []string{"tools", "web", "systemPrompt", "fs"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg := resolveConfig(config)
			toolRt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("tool-web: tools service missing")
			}
			webRt, ok := web.Of(ctx)
			if !ok {
				return fmt.Errorf("tool-web: web service missing")
			}
			sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if !ok {
				return fmt.Errorf("tool-web: systemPrompt service missing")
			}
			fsLocal, ok := cordis.GetAs[*fs.Local](ctx, "fs")
			if !ok {
				return fmt.Errorf("tool-web: fs service missing")
			}
			// Register each enabled tool. Both disposers are folded into
			// one fiber-scoped effect.
			var disposers []func()
			if cfg.Search {
				d, err := applyWebSearchTool(sp, toolRt, cfg, webRt)
				if err != nil {
					rollbackDisposers(disposers)
					return err
				}
				disposers = append(disposers, d)
			}
			if cfg.Fetch {
				d, err := applyWebFetchTool(sp, toolRt, cfg, webRt)
				if err != nil {
					rollbackDisposers(disposers)
					return err
				}
				disposers = append(disposers, d)
			}
			if cfg.Download {
				d, err := applyWebDownloadTool(sp, toolRt, cfg, webRt, fsLocal)
				if err != nil {
					rollbackDisposers(disposers)
					return err
				}
				disposers = append(disposers, d)
			}
			if err := ctx.Effect(func() (func() error, error) {
				return func() error {
					rollbackDisposers(disposers)
					return nil
				}, nil
			}); err != nil {
				rollbackDisposers(disposers)
				return fmt.Errorf("tool-web: register effect: %w", err)
			}
			return nil
		},
	}
}

// rollbackDisposers runs each disposer once. Used when a partial
// registration fails so we don't leak earlier registrations. The tool
// disposers themselves are idempotent (deleting an absent tool is a
// no-op), so calling them twice is safe.
func rollbackDisposers(disposers []func()) {
	for _, d := range disposers {
		if d != nil {
			d()
		}
	}
}
