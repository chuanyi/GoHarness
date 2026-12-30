package typertgateway

import (
	"encoding/json"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/settings"
	"go-harness/llm/llm"
)

// TestLlmEventBridge verifies that the internal llm.AdaptersUpdated cordis
// event is republished on the wire as a {type:"emit", event:"llm/adapters-updated"}
// frame. Without this, the browser's ui-model-selection catalog resolver
// never refreshes when a new pi-ai route is registered, so the new model
// stays invisible in the composer picker.
func TestLlmEventBridge(t *testing.T) {
	ctx := cordis.New()
	stop := startLlmEventBridges(ctx)
	defer func() { _ = stop() }()

	// Subscribe to the wire forwarder; the bridge must publish on the
	// internal event. Tests observe via the tap helper (forwards
	// frames from the per-subscriber queue into a buffered channel).
	ch, unsubscribe := TapSubscribeForTest(GlobalEventForwarder(), 16)
	defer unsubscribe()

	// Fire the internal event from a fake LlmRuntime shape. The runtime's
	// emitUpdated is `cordis.Emit(ctx, AdaptersUpdated, struct{}{})`.
	cordis.Emit(ctx, llm.AdaptersUpdated, struct{}{})

	select {
	case raw := <-ch:
		var frame map[string]any
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if frame["type"] != "emit" {
			t.Fatalf("frame.type = %v, want emit", frame["type"])
		}
		if frame["event"] != "llm/adapters-updated" {
			t.Fatalf("frame.event = %v, want llm/adapters-updated", frame["event"])
		}
	case <-time.After(time.Second):
		t.Fatal("no frame received within 1s")
	}
}

// TestLlmEventBridgeStopsOnDispose verifies the bridge stops publishing
// after its disposer runs. Re-emitting the internal event after dispose
// must not produce a wire frame.
func TestLlmEventBridgeStopsOnDispose(t *testing.T) {
	ctx := cordis.New()
	stop := startLlmEventBridges(ctx)
	ch, unsubscribe := TapSubscribeForTest(GlobalEventForwarder(), 16)
	defer unsubscribe()

	// First emit: should arrive.
	cordis.Emit(ctx, llm.AdaptersUpdated, struct{}{})
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("no frame before dispose")
	}

	// Dispose the bridge.
	if err := stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// Second emit: must NOT arrive.
	cordis.Emit(ctx, llm.AdaptersUpdated, struct{}{})
	select {
	case raw := <-ch:
		t.Fatalf("frame arrived after dispose: %s", string(raw))
	case <-time.After(200 * time.Millisecond):
	}
}

// TestSettingsEventBridge verifies that the internal settings/updated
// cordis event is republished on the wire as
// {type:"emit", event:"settings/document-updated"}. Without this bridge,
// the frontend's SettingsDescribeMirror and the Models page keep stale
// snapshots of the settings document after every mutate.
func TestSettingsEventBridge(t *testing.T) {
	ctx := cordis.New()
	stop := startLlmEventBridges(ctx)
	defer func() { _ = stop() }()

	ch, unsubscribe := TapSubscribeForTest(GlobalEventForwarder(), 16)
	defer unsubscribe()

	cordis.Emit(ctx, settings.UpdatedEvent, settings.UpdatedPayload{NS: "llm-pi-ai"})

	select {
	case raw := <-ch:
		var frame map[string]any
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if frame["type"] != "emit" {
			t.Fatalf("frame.type = %v, want emit", frame["type"])
		}
		if frame["event"] != "settings/document-updated" {
			t.Fatalf("frame.event = %v, want settings/document-updated", frame["event"])
		}
	case <-time.After(time.Second):
		t.Fatal("no frame received within 1s")
	}
}
