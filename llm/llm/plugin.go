package llm

import (
	"gocordis/cordis"
	"gocordis/loader"
)

func init() { loader.Register("llm", Plugin()) }

// Plugin is the compiled "llm" plugin: provides the LlmRuntime service
// (dsh: class LlmRuntime extends Service { super(ctx, 'llm') }).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "llm",
		Apply: func(ctx *cordis.Context, config any) error {
			rt := NewRuntime(ctx)
			_, err := ctx.Provide("llm", rt, nil)
			return err
		},
	}
}
