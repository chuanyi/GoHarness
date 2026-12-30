//go:build !windows

package pwsandbox

import (
	"gocordis/cordis"
	"gocordis/loader"
)

// pwsh is Windows-only. On non-Windows hosts the plugin registers
// itself as a no-op so cordis.yml entries remain portable.
func pluginFactory() *cordis.Plugin {
	return &cordis.Plugin{
		Name: LoaderName,
		Apply: func(_ *cordis.Context, _ any) error {
			return nil
		},
	}
}

// Plugin returns the no-op pwsh-sandbox plugin on non-Windows.
func Plugin() *cordis.Plugin { return pluginFactory() }

func init() { loader.Register(LoaderName, Plugin()) }
