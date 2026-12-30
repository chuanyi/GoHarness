package sessionprojection

// Plugin mount for the session-projection registry.

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
)

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory for session-projection
// (dsh: name='session-projection', inject=['sessions'],
// provide='sessionProjections').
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
	r := newRegistry(ctx, store)
	if _, err := ctx.Provide(ServiceName, r, nil); err != nil {
		return err
	}
	return nil
}
