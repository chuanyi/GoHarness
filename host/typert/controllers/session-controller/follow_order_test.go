package sessioncontroller

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"go-harness/llm/llm"
)

// TestFollowDeliversGapsFromTheLogInOrder: event broadcasts can reach a
// follower out of seq order (two goroutines append concurrently and emit
// after releasing the log lock) or not at all (slow consumer). The
// follower must still see every event exactly once, in order. Regression:
// a frame behind nextSeq was skipped for good — a steered agent-message
// user/message vanished from the TUI whenever its broadcast lost the race
// to the next event's.
func TestFollowDeliversGapsFromTheLogInOrder(t *testing.T) {
	_, sc, parent, _ := setupUpdateQueueTest(t)
	sess := parent

	frames := make(chan json.RawMessage, 8)
	orig := hostFrameSubscribe
	hostFrameSubscribe = func() (<-chan json.RawMessage, func()) { return frames, func() {} }
	defer func() { hostFrameSubscribe = orig }()

	var mu sync.Mutex
	var written []map[string]any
	write := func(v any) error {
		raw, _ := json.Marshal(v)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		mu.Lock()
		written = append(written, m)
		mu.Unlock()
		return nil
	}
	abort := make(chan struct{})
	done := make(chan struct{})
	payload, _ := json.Marshal(map[string]any{"address": map[string]any{"kind": "session", "sessionId": sess.ID()}})
	go func() {
		defer close(done)
		sc.serveSessionFollow(payload, abort, write)
	}()
	waitWritten := func(n int) []map[string]any {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			got := append([]map[string]any(nil), written...)
			mu.Unlock()
			if len(got) >= n {
				return got
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("follower wrote %d frames, want %d", len(written), n)
		return nil
	}
	snapshot := waitWritten(1)[0]
	if snapshot["type"] != "snapshot" {
		t.Fatalf("first frame = %v", snapshot["type"])
	}

	first := sess.Append("user/message", llm.NewUserMessage("steered"))
	second := sess.Append("turn/start", map[string]any{"turn": 9})
	frameFor := func(seq int64) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"type": "event", "sessionId": sess.ID(), "seq": seq})
		return raw
	}
	// Only the later broadcast arrives (the earlier lost the race)…
	frames <- frameFor(second.Seq)
	// …and the earlier one shows up late: it must not be written twice.
	frames <- frameFor(first.Seq)
	got := waitWritten(3)
	time.Sleep(50 * time.Millisecond)
	close(abort)
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(written) != 3 {
		t.Fatalf("frames = %d, want snapshot + 2 events: %v", len(written), written)
	}
	for i, want := range []int64{first.Seq, second.Seq} {
		f := got[1+i]
		if f["type"] != "event" || int64(f["seq"].(float64)) != want {
			t.Fatalf("frame %d = %v, want event seq %d", 1+i, f, want)
		}
	}
	ev := got[1]["event"].(map[string]any)
	if ev["type"] != "user/message" {
		t.Fatalf("gap frame carries %v, want the user/message from the log", ev["type"])
	}
}
