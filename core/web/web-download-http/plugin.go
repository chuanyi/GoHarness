package downloadhttp

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/web"
)

// init registers the download provider plugin under the loader
// registry; boot/register.go blank-imports this package.
func init() { loader.Register("web-download-http", Plugin()) }

// Config is the loader-supplied configuration for the download provider.
// All fields are optional; the plugin applies Defaults() first and then
// overlays the map values.
type Config struct {
	MaxResponseBytes int64
	MaxBytes         int64
	TimeoutMs        int
	MaxRedirects     int
	UserAgent        string
}

// resolveConfig decodes the loader config map with defaults.
func resolveConfig(config any) (Config, error) {
	def := Defaults()
	c := Config(Defaults())
	_ = def
	_ = c
	m, ok := config.(map[string]any)
	if !ok || m == nil {
		return c, nil
	}
	if v, ok := m["maxResponseBytes"].(int64); ok && v > 0 {
		c.MaxResponseBytes = v
	}
	if v, ok := m["maxBytes"].(int64); ok && v > 0 {
		c.MaxBytes = v
	}
	if v, ok := m["timeoutMs"].(int); ok && v > 0 {
		c.TimeoutMs = v
	}
	if v, ok := m["maxRedirects"].(int); ok && v >= 0 {
		c.MaxRedirects = v
	}
	if v, ok := m["userAgent"].(string); ok && v != "" {
		c.UserAgent = v
	}
	if err := assertPositiveFinite("maxResponseBytes", c.MaxResponseBytes); err != nil {
		return c, err
	}
	if err := assertPositiveFinite("maxBytes", c.MaxBytes); err != nil {
		return c, err
	}
	if err := assertTimeoutMs(c.TimeoutMs); err != nil {
		return c, err
	}
	if err := assertNonNegativeInteger("maxRedirects", c.MaxRedirects); err != nil {
		return c, err
	}
	return c, nil
}

func assertPositiveFinite(name string, v int64) error {
	if v <= 0 {
		return fmt.Errorf("web-download-http: %s must be a positive finite number", name)
	}
	return nil
}

func assertTimeoutMs(v int) error {
	if v <= 0 {
		return fmt.Errorf("web-download-http: timeoutMs must be a positive finite number")
	}
	if v > 2_147_483_647 {
		return fmt.Errorf("web-download-http: timeoutMs must be no greater than 2147483647")
	}
	return nil
}

func assertNonNegativeInteger(name string, v int) error {
	if v < 0 {
		return fmt.Errorf("web-download-http: %s must be a non-negative integer", name)
	}
	return nil
}

// Plugin mounts the download provider onto the seam. Inject: ["web"]
// gates Apply until the web plugin has provided the seam.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "web-download-http",
		Inject: []string{"web"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			webRt, ok := web.Of(ctx)
			if !ok {
				return fmt.Errorf("web-download-http: web service missing")
			}
			provider := NewHttpDownloadProvider(Limits(cfg))
			disposer := webRt.RegisterDownloadProvider(provider)
			if err := ctx.Effect(func() (func() error, error) {
				return func() error {
					disposer()
					return nil
				}, nil
			}); err != nil {
				return fmt.Errorf("web-download-http: register effect: %w", err)
			}
			return nil
		},
	}
}
