package typertregistry

import (
	"gocordis/cordis"
	"gocordis/loader"
)

// Plugin provides the typertRegistry service (the canonical Registry
// singleton). Step 6 of the P0-1 Typert spine migration.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "typert-registry",
		Apply: func(ctx *cordis.Context, _ any) error {
			r := NewRegistry()
			_, err := ctx.Provide("typertRegistry", r, nil)
			return err
		},
	}
}

func init() { loader.Register("typert-registry", Plugin()) }
