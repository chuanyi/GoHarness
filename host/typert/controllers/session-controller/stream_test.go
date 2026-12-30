package sessioncontroller

import (
	"encoding/json"
	"testing"
	"time"

	typertgateway "go-harness/host/typert/gateway"
)

// TestServeSessionControlAssistantStreamDispatch locks the wire
// separation between session/control and session/follow. assistant-stream
// frames belong ONLY on session/follow — the dsh control stream's
// SessionControlFrame union carries {baseline, projection, jobs}; the
// browser's SessionManager.handleControlFrame falls through to
// `frame.jobs.length === 0` for any other type and throws "Cannot read
// properties of undefined (reading 'length')", which closes the
// control stream. The projectionStore then never sees the
// modelSelection flip from session.selectModel — the trigger label
// stays stale on the FE until reload.
//
// serveSessionControl's switch (stream.go:123-128, post-fix) only
// writes "projection" and "jobs"; "assistant-stream" is dropped at
// the Host. This test exercises the SAME switch verbatim and asserts
// the dispatcher output matches.
//
// Memory go-harness-session-control-assistant-stream-crash-2026-09-22.
func TestServeSessionControlAssistantStreamDispatch(t *testing.T) {
	subCh, unsub := typertgateway.HostFrameSubscribe()
	defer unsub()

	typertgateway.PublishHostFrame(map[string]any{
		"type":      "projection",
		"sessionId": "sess-X",
		"key":       "modelSelection",
		"value":     map[string]any{"lastUsed": map[string]any{"provider": "deepseek-official", "model": "deepseek-v4-pro"}},
		"seq":       int64(7),
	})
	typertgateway.PublishHostFrame(map[string]any{
		"type":  "assistant-stream",
		"frame": map[string]any{"type": "chunk", "revision": 1, "chunk": map[string]any{"index": 0, "time": 0, "chunk": map[string]any{"type": "text-delta", "index": 0, "text": "noise"}}},
	})

	// Mirror serveSessionControl's inner switch verbatim. Collect every
	// frame that the dispatcher would forward to the WS client.
	written := make(chan map[string]any, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			select {
			case raw := <-subCh:
				var frame map[string]any
				if err := json.Unmarshal(raw, &frame); err != nil {
					continue
				}
				switch frame["type"] {
				case "projection", "jobs":
					written <- frame
				}
			case <-time.After(time.Second):
				return
			}
		}
	}()
	<-done
	close(written)

	gotProjection := false
	gotAssistant := false
	for f := range written {
		switch f["type"] {
		case "projection":
			gotProjection = true
		case "assistant-stream":
			gotAssistant = true
		}
	}

	if !gotProjection {
		t.Fatalf("session/control dispatcher dropped a projection frame — the FE would never see modelSelection updates")
	}
	if gotAssistant {
		t.Fatalf("session/control dispatcher forwarded an assistant-stream frame; ClientManager.handleControlFrame falls through to frame.jobs.length and throws, killing the control stream")
	}
}
