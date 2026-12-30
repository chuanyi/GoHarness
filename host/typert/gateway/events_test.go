// regression tests for dispatchHostFrame (events.go).
//
// Background (2026-09-17 final-assistant-message bug): dispatchHostFrame used
//
//	for sub := range hostFrameSubs {
//	    select {
//	    case sub.ch <- raw:
//	    default: // 慢消费者丢帧
//	    }
//	}
//
// which silently dropped frames when a subscriber's buffered channel
// (cap=64) was full. With subagent + LLM bursts emitting ~thousands of
// assistant-stream frames in seconds, buffer overflow happened routinely.
// The FE's ClientAssistantStream.acceptFrame rebaselines on the first
// chunk index gap, which triggers events.restart() in
// client/sessions/session.ts. With many gaps per attempt, the FE flaps
// between streams and the durable re-fetch races against the final
// assistant/message settlement, leaving the final message unrendered
// (restart+refresh was the only fix the user had).
//
// Fix: blocking send + buffer cap 64 → 1024. These tests pin the
// post-fix contract (no silent loss, blocking under backpressure,
// multi-subscriber isolation).
package typertgateway

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// snapshot/restore hostFrameSubs so concurrent package tests (other
// gateway tests register their own subscribers) don't pollute these runs.
func withHostFrameSubs(t *testing.T, fn func()) {
	t.Helper()
	hostFrameMu.Lock()
	saved := map[*hostFrameSub]struct{}{}
	for k, v := range hostFrameSubs {
		saved[k] = v
	}
	hostFrameSubs = map[*hostFrameSub]struct{}{}
	hostFrameMu.Unlock()
	defer func() {
		hostFrameMu.Lock()
		hostFrameSubs = saved
		hostFrameMu.Unlock()
	}()
	fn()
}

// dispatch via the package-level function (the legacy Hub wrapper
// was removed in commit 4; dispatchHostFrame is now a top-level
// function operating on the package-level hostFrameSubs map).
func dispatchOne(payload map[string]any) {
	PublishHostFrame(payload)
}

// TestDispatchHostFrame_BlocksWhenSubscriberSlow subscribes a slow
// subscriber that never reads, fills the buffer past 1024, and asserts
// that the dispatch goroutine blocks (does NOT return immediately via
// the silent-drop default branch) and that the dispatched frames arrive
// in order after the buffer drains. Pre-fix this test fails: dispatch
// returns immediately and frames beyond buffer cap are silently lost.
func TestDispatchHostFrame_BlocksWhenSubscriberSlow(t *testing.T) {
	withHostFrameSubs(t, func() {
		ch, unsub := hostFrameSubscribe()
		defer unsub()
		const N = 1100 // > buffer cap (1024)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < N; i++ {
				dispatchOne(map[string]any{"i": i})
			}
		}()
		select {
		case <-done:
			t.Fatalf("dispatch returned before subscriber drained; pre-fix silent-drop regression")
		case <-time.After(50 * time.Millisecond):
			// expected: dispatch parked because buffer (cap 1024) is full
		}
		var got []int
		timeout := time.After(5 * time.Second)
		for len(got) < N {
			select {
			case raw := <-ch:
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				got = append(got, int(m["i"].(float64)))
			case <-timeout:
				t.Fatalf("only got %d/%d frames after 5s", len(got), N)
			}
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("dispatch goroutine still parked after drain")
		}
		for i, v := range got {
			if v != i {
				t.Fatalf("frame %d != %d (out of order or dropped)", i, v)
			}
		}
	})
}

// TestDispatchHostFrame_DoesNotLoseFrames ensures no frame is silently
// dropped when a healthy subscriber drains concurrently with dispatch.
func TestDispatchHostFrame_DoesNotLoseFrames(t *testing.T) {
	withHostFrameSubs(t, func() {
		ch, unsub := hostFrameSubscribe()
		defer unsub()
		const N = 500
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < N; i++ {
				raw := <-ch
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Errorf("unmarshal: %v", err)
					return
				}
			}
		}()
		for i := 0; i < N; i++ {
			dispatchOne(map[string]any{"i": i})
		}
		wg.Wait()
	})
}

// TestDispatchHostFrame_MultipleSubscribersAllReceive pins that blocking
// send reaches every subscriber (no early-return on the first slow one).
func TestDispatchHostFrame_MultipleSubscribersAllReceive(t *testing.T) {
	withHostFrameSubs(t, func() {
		ch1, unsub1 := hostFrameSubscribe()
		ch2, unsub2 := hostFrameSubscribe()
		ch3, unsub3 := hostFrameSubscribe()
		defer unsub1()
		defer unsub2()
		defer unsub3()
		const N = 200
		drain := func(ch <-chan json.RawMessage, name string) {
			for i := 0; i < N; i++ {
				select {
				case raw := <-ch:
					var m map[string]any
					if err := json.Unmarshal(raw, &m); err != nil {
						t.Errorf("%s unmarshal: %v", name, err)
						return
					}
				case <-time.After(2 * time.Second):
					t.Errorf("%s got only %d/%d frames", name, i, N)
					return
				}
			}
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); drain(ch1, "sub1") }()
		go func() { defer wg.Done(); drain(ch2, "sub2") }()
		go func() { defer wg.Done(); drain(ch3, "sub3") }()
		for i := 0; i < N; i++ {
			dispatchOne(map[string]any{"i": i})
		}
		wg.Wait()
	})
}
