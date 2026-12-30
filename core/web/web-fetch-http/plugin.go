package fetchhttp

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/web"
)

// init registers the http fetch provider plugin under the loader
// registry; boot/register.go blank-imports this package.
func init() { loader.Register("web-fetch-http", Plugin()) }

// Config is the loader-supplied configuration for the fetch provider.
// All fields are optional; the plugin applies DefaultLimits() first and
// then overlays the map values.
type Config struct {
	MaxResponseBytes int
	MaxBodyChars     int
	TimeoutMs        int
	MaxRedirects     int
	UserAgent        string
}

// resolveConfig decodes the loader config map with defaults.
func resolveConfig(config any) (Config, error) {
	c := Config{
		MaxResponseBytes: 5_000_000,
		MaxBodyChars:     100_000,
		TimeoutMs:        30_000,
		MaxRedirects:     5,
		UserAgent:        DefaultUserAgent,
	}
	m, ok := config.(map[string]any)
	if !ok || m == nil {
		return c, nil
	}
	if v, ok := m["maxResponseBytes"].(int); ok && v > 0 {
		c.MaxResponseBytes = v
	}
	if v, ok := m["maxBodyChars"].(int); ok && v > 0 {
		c.MaxBodyChars = v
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
	if err := assertPositiveFinite("maxBodyChars", c.MaxBodyChars); err != nil {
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

// assertPositiveFinite validates a resource cap. We accept the value as
// a positive integer (Go's int is always finite; we don't need to check
// NaN/Inf which only apply to floats).
func assertPositiveFinite(name string, v int) error {
	if v <= 0 {
		return fmt.Errorf("web-fetch-http: %s must be a positive finite number", name)
	}
	return nil
}

// assertTimeoutMs bounds the per-fetch deadline to a value Node's
// timer subsystem would not silently coerce to 1 ms (max int32).
// In Go, a time.Duration larger than math.MaxInt64 nanoseconds is
// silently capped; the Go equivalent guard is the int64 range check
// below. A 30_000 default is far below this; the assertion catches
// a misconfigured value before the timer wraps.
func assertTimeoutMs(v int) error {
	if v <= 0 {
		return fmt.Errorf("web-fetch-http: timeoutMs must be a positive finite number")
	}
	if v > 2_147_483_647 {
		return fmt.Errorf("web-fetch-http: timeoutMs must be no greater than 2147483647")
	}
	return nil
}

// assertNonNegativeInteger ensures the redirect hop cap is non-negative
// (0 = follow no redirects).
func assertNonNegativeInteger(name string, v int) error {
	if v < 0 {
		return fmt.Errorf("web-fetch-http: %s must be a non-negative integer", name)
	}
	return nil
}

// Plugin mounts the fetch provider onto the seam. Inject: ["web"] gates
// Apply until the web plugin has provided the seam.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "web-fetch-http",
		Inject: []string{"web"},
		Apply: func(ctx *cordis.Context, config any) error {
			cfg, err := resolveConfig(config)
			if err != nil {
				return err
			}
			webRt, ok := web.Of(ctx)
			if !ok {
				return fmt.Errorf("web-fetch-http: web service missing")
			}
			provider := NewHttpFetchProvider(Limits(cfg))
			disposer := webRt.RegisterFetchProvider(provider)
			// Attach the disposer to the fiber so it runs at unload.
			if err := ctx.Effect(func() (func() error, error) {
				return func() error {
					disposer()
					return nil
				}, nil
			}); err != nil {
				return fmt.Errorf("web-fetch-http: register effect: %w", err)
			}
			return nil
		},
	}
}
