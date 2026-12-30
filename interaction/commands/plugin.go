package commands

// Plugin mount for the human-command registry.

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
)

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"sessions"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return fmt.Errorf("%s: sessions service missing", PluginName)
	}
	r := newRuntime(ctx, store)
	if _, err := ctx.Provide(ServiceName, r, nil); err != nil {
		return err
	}
	return nil
}
