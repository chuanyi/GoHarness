// Package compactionimageoffload is the Go port of
// @deepseek-ai/dsh-compaction-image-offload: when an image-capable route
// rejects a request as over its image budget (IMAGE_OFFLOAD_REQUIRED with
// offloadImages), record one durable image/offload decision selecting the
// oldest retained input occurrences and retry the step. The retry spends no
// provider retry budget; later requests keep the omission across route
// changes, resume, and replay (core/session image_offload.go).
package compactionimageoffload

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/llm/llm"
)

// PluginName is the cordis plugin name.
const PluginName = "compaction-image-offload"

// Plugin mounts the agent/request-error recovery listener (no config).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := cordis.OnWaterfall(ctx, agent.RequestErrorEvent,
				func(p *agent.RequestErrorPayload, next func() (*agent.RequestErrorAction, error)) (*agent.RequestErrorAction, error) {
					failure, _ := p.Failure.(*llm.LlmFailure)
					if failure == nil || failure.Code != llm.CodeImageOffloadRequired || failure.OffloadImages <= 0 || p.Agent == nil {
						return next()
					}
					sess := p.Agent.Session()
					// Nothing left to offload: delegate so ordinary recovery
					// (or the turn error) applies.
					if !sess.HasRetainedInputImages() {
						return next()
					}
					count := failure.OffloadImages
					// The durable decision is appended by the loop after the
					// waterfall returns (RequestErrorAction.Repair).
					return &agent.RequestErrorAction{Kind: "retry", Repair: func() bool {
						return sess.OffloadOldestImages(count)
					}}, nil
				})
			return err
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }
