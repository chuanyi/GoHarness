// Llm → wire event bridge: the llm runtime emits `AdaptersUpdated` as a
// Go-internal cordis event, but the browser's ui-model-selection
// resolver listens on the wire event `llm/adapters-updated` (see
// web-frontend/.../ui-model-selection/src/client/service.ts:57). Without
// this bridge, adding a new pi-ai route via settings.mutate registers
// the route + directory on the Go side but the frontend's cached
// `session.modelCatalog` snapshot is never refreshed — the new model
// stays invisible in the composer picker until a full connection reset.
//
// The same pattern applies to settings: `core/settings` emits
// `settings/updated` (Go-internal) on every committed write, but the
// frontend's SettingsDescribeMirror (ui-settings/index.ts:62) and
// Models page (ui-settings-models/index.ts:117) listen for the wire
// event `settings/document-updated`. Without a bridge, a fresh
// provider added through the Models UI doesn't show up in the page
// until the next connection reset.
//
// Both bridges listen on the internal event and republish through
// `GlobalEventForwarder`, which the gateway's WS downlink serializes
// as a `{type:"emit", event, args}` frame on /api/remote.mux $events.
// The frontend's connection.Emitter then dispatches it back to the
// named listener.

package typertgateway

import (
	"gocordis/cordis"

	"go-harness/core/settings"
	"go-harness/llm/llm"
)

// startLlmEventBridges subscribes to Go-internal llm + settings events
// and republishes them on the wire. Returns a disposer the caller wires
// into a ctx.Effect so the bridge lifetime tracks the gateway plugin.
func startLlmEventBridges(ctx *cordis.Context) func() error {
	disposeAdapters, adaptersErr := cordis.On(ctx, llm.AdaptersUpdated, func(struct{}) {
		// Payload-free emit; the args carry no per-event data — the
		// frontend re-reads its view through session.modelCatalog
		// (also driven by the same listener chain).
		GlobalEventForwarder().Publish(map[string]any{
			"type": "llm/adapters-updated",
		})
	})
	disposeSettings, settingsErr := cordis.On(ctx, settings.UpdatedEvent, func(_ settings.UpdatedPayload) {
		// The frontend's describe mirror reads settings.describe to
		// rebuild its view; any committed write must invalidate that
		// cache or the Models page won't reflect the new provider.
		GlobalEventForwarder().Publish(map[string]any{
			"type": "settings/document-updated",
		})
	})
	if adaptersErr != nil && settingsErr != nil {
		// Both bridges failed to subscribe — the runtime / settings
		// service is not mounted yet. Return a no-op disposer; the
		// next connection/reset will pick up the live state.
		return func() error { return nil }
	}
	return func() error {
		if disposeAdapters != nil {
			disposeAdapters()
		}
		if disposeSettings != nil {
			disposeSettings()
		}
		return nil
	}
}
