package terminal

import (
	"gocordis/cordis"
	"gocordis/loader"
)

// Plugin returns the cordis plugin that registers the PTY service
// under "terminals". Apply runs after `agents` (Inject) so the live
// owner check resolves.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"agents"},
		Apply: func(ctx *cordis.Context, _ any) error {
			svc := NewTerminalSessionService(ctx)
			if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
				return err
			}
			ctx.Logger().Info("terminal service ready")
			return nil
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }
