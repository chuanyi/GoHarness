// deepseek-llm-api-extensions plugin: provides the
// `deepseekLlmApiExtensions` cordis service. llm-deepseek consumes it
// after serializing its base request body (see dsh
// @deepseek-ai/dsh-llm-deepseek; go-harness integration is a follow-up
// once llm-deepseek is rewired onto the new request path).
package deepseekllmapiext

import (
	"gocordis/cordis"
	"gocordis/loader"
)

func init() { loader.Register("deepseek-llm-api-extensions", Plugin()) }

// Plugin provides the registry service (dsh: plugin name
// 'deepseek-llm-api-extensions', no required inject — the registry is
// always available; consumers that need a specific field opt in by
// registering their own provider from inside Apply).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "deepseek-llm-api-extensions",
		Apply: func(ctx *cordis.Context, _ any) error {
			r := NewRegistry()
			if _, err := ctx.Provide(ServiceName, r, nil); err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return nil, nil
			})
		},
	}
}
