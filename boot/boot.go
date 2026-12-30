// Package boot wires the go-harness process: it owns the plugin registry
// population (blank imports below), the home-directory service, and the
// loader mount of cordis.yml. The dsh profile/patch layering lands in a
// later phase — the slice boots a single config file.
package boot

import (
	"os"
	"path/filepath"

	"gocordis/cordis"
	"gocordis/loader"
)

// Home is the ctx service "home": the harness data directory layout
// (dsh $DSH_HOME subset).
type Home struct {
	Dir         string // GOHARNESS_HOME or ~/.go-harness
	SessionsDir string
}

// SessionsDirPath exposes the sessions directory to persistence (the
// homeProvider interface in core/session-persistence).
func (h Home) SessionsDirPath() string { return h.SessionsDir }

// DirPath exposes the home directory to storage (the homeProvider interface
// in core/storage).
func (h Home) DirPath() string { return h.Dir }

// ResolveHome computes the home directory (env override wins).
func ResolveHome() Home {
	dir := os.Getenv("GOHARNESS_HOME")
	if dir == "" {
		if userDir, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(userDir, ".go-harness")
		} else {
			dir = ".go-harness"
		}
	}
	return Home{Dir: dir, SessionsDir: filepath.Join(dir, "sessions")}
}

// Boot creates the root context and mounts the plugin tree from a cordis.yml
// config file. The returned loader owns the mounted fibers.
func Boot(configPath string) (*cordis.Context, *loader.Loader, error) {
	return BootFrom(configPath, configPath)
}

// BootFrom resolves packaged resources against the original config location.
func BootFrom(configPath, source string) (*cordis.Context, *loader.Loader, error) {
	ctx := cordis.New()
	if _, err := ctx.Provide("configDir", filepath.Dir(source), nil); err != nil {
		return nil, nil, err
	}
	l := loader.New(ctx)
	if err := l.LoadFile(configPath); err != nil {
		return nil, nil, err
	}
	return ctx, l, nil
}

func init() {
	loader.Register("boot", Plugin())
}

// Plugin provides the home service.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "boot",
		Apply: func(ctx *cordis.Context, config any) error {
			home := ResolveHome()
			ctx.Logger().Info("home directory", "dir", home.Dir)
			_, err := ctx.Provide("home", home, nil)
			return err
		},
	}
}
