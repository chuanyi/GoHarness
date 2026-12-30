package typertgateway

import (
	"encoding/json"
)

// TapSubscribeForTest installs a Subscribe writeFrame that pushes
// frames into a buffered channel for test observation. Exported
// because tests in other packages (e.g. session-controller/bridge_test)
// need it. dsh parity: tests observe the $events stream the same way
// a real WS consumer would (pull frames from the per-subscriber
// queue). Test-only helper; production code must not use this —
// production consumers provide their own TCP writeFrame that blocks
// under backpressure.
//
// Usage:
//
//	ch, unsub := TapSubscribeForTest(GlobalEventForwarder(), 64)
//	defer unsub()
//	for raw := range ch { ... }
func TapSubscribeForTest(f *eventForwarder, cap int) (<-chan json.RawMessage, func()) {
	ch := make(chan json.RawMessage, cap)
	_, unsub, _ := f.Subscribe(func(frame json.RawMessage) error {
		select {
		case ch <- frame:
		default:
			// Drop on full buffer (test-side diagnostic only).
		}
		return nil
	})
	return ch, unsub
}
