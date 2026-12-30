package typertloader

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	typertregistry "go-harness/host/typert/registry"
)

// Plugin provides the typertCatalog service — the assembled catalog of
// methods + plugins served to the browser. Step 6 of the P0-1 Typert
// spine migration.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "typert-loader",
		Inject: []string{"typertRegistry"},
		Apply: func(ctx *cordis.Context, _ any) error {
			registry, ok := cordis.GetAs[*typertregistry.Registry](ctx, "typertRegistry")
			if !ok {
				return fmt.Errorf("typert-loader: typertRegistry service missing")
			}
			snapshot := registry.Snapshot()
			plugins := []PluginView{}
			cat := Build(snapshot, plugins)
			_, err := ctx.Provide("typertCatalog", cat, nil)
			return err
		},
	}
}

func init() { loader.Register("typert-loader", Plugin()) }
