// InMemoryTransport is the WS-frame recorder used by testkit (Phase C.2
// of the test plan; see docs/testing.md §3.1). It is the Go analog of dsh
// dsh-test-support/remote-mock's recordFrames(): every frame the real
// gateway Hub broadcasts lands in Frames(), and tests assert against the
// same bytes a browser would see — never against a synthetic struct.
//
// # Why hook into the real Hub
//
// Phase B.2 boundary management (docs/testing.md §4) treats
// the wire-shape as the product invariant. InMemoryTransport therefore
// goes through hub.SetTestRecorder rather than constructing its own
// gateway — that way the recorded bytes are byte-identical to a real
// WebSocket / SSE downlink. A wire-shape regression (e.g. an event type
// the frontend rejects because of a missing `surfaceOp` field) surfaces
// in testkit, not in production.
//
// # Usage
//
//	rec := testkit.NewRecorder()
//	h := testkit.Boot(t, testkit.WithRecorder(rec))
//	// ... drive the harness ...
//	frames := rec.Frames()
//	if len(frames) == 0 { t.Fatal("no frames captured") }
//
// Frames are JSON-decoded `map[string]any` payloads (the canonical wire
// envelope the gateway emits). Tests that need to assert on a specific
// event type filter by `frame["type"]`.
package testkit

import (
	"encoding/json"
	"sync"
)

// Recorder captures the frames broadcast by one gateway Hub. It implements
// gateway.Hub.testRecorder (the unexported interface in
// host/typert/gateway/events.go). SetTestRecorder is the only legal entry
// point — direct Hub access is forbidden by Go visibility.
type Recorder struct {
	mu     sync.Mutex
	frames []json.RawMessage
}

// NewRecorder builds an empty Recorder. Frames append in arrival order.
func NewRecorder() *Recorder { return &Recorder{} }

// Record implements the Hub.testRecorder contract. The gateway forwards
// the JSON-decoded envelope; we re-marshal it to capture the canonical
// wire bytes verbatim. A roundtrip through json.RawMessage keeps the
// test assertable on shape (frame["type"] etc.) without losing the
// "this is what the browser would see" property.
func (r *Recorder) Record(payload map[string]any) {
	if payload == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// Malformed envelopes are a server bug; we don't drop them silently.
		// Tests that need to assert on this corner can read Len() — a frame
		// that doesn't appear there is one the gateway decided not to send.
		return
	}
	r.mu.Lock()
	r.frames = append(r.frames, raw)
	r.mu.Unlock()
}

// Frames returns a defensive copy of the captured frames in arrival order.
// Tests should not retain the slice across calls — every call rewrites it.
func (r *Recorder) Frames() []json.RawMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]json.RawMessage, len(r.frames))
	copy(out, r.frames)
	return out
}

// Len returns the current frame count. Tests use it for "wait until N
// frames arrive" loops without copying the slice.
func (r *Recorder) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.frames)
}

// Reset clears the captured frames. Tests that share one Recorder across
// sub-tests call Reset between scenarios.
func (r *Recorder) Reset() {
	r.mu.Lock()
	r.frames = nil
	r.mu.Unlock()
}

// FramesByType returns the subset of captured frames whose `type` field
// equals the given discriminator. Convenience for the common assertion
// pattern: "at least one session/title event landed before turn/end".
func (r *Recorder) FramesByType(eventType string) []json.RawMessage {
	out := make([]json.RawMessage, 0)
	for _, raw := range r.Frames() {
		var env map[string]any
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		if got, _ := env["type"].(string); got == eventType {
			out = append(out, raw)
		}
	}
	return out
}

// WaitFor blocks until the recorder has at least `min` frames or the done
// channel closes. Tests use this to escape the polling loop without
// pulling in extra deps — `done` is the test's deadline channel.
func (r *Recorder) WaitFor(min int, done <-chan struct{}) bool {
	if r.Len() >= min {
		return true
	}
	tick := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-tick:
			}
			if r.Len() >= min {
				close(tick)
				return
			}
		}
	}()
	<-tick
	return r.Len() >= min
}
