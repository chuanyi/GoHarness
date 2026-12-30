package persistence

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
)

// TestFlushIgnoresOtherSessionsWrites pins the schedule delivery barrier:
// Flush of one session must not wait on the store-wide write counter.
// That wait raced other sessions' checkpoints (Add from zero during Wait
// → "WaitGroup is reused before previous Wait has returned" panic, a
// crash seen in probe-schedule) and starved while another session kept
// writing, so a delivered reminder never committed.
func TestFlushIgnoresOtherSessionsWrites(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	sessions := session.NewStore(ctx)
	target := sessions.Prepare("target", session.PrepareOptions{})
	st.track(target)
	var busy []*session.Session
	for i := 0; i < 4; i++ {
		s := sessions.Prepare(fmt.Sprintf("busy-%d", i), session.PrepareOptions{})
		st.track(s)
		busy = append(busy, s)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, s := range busy {
		wg.Add(1)
		go func(s *session.Session) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				s.Append("user/message", map[string]any{"n": n})
				st.markDirty(s.ID())
				_ = st.Checkpoint(s.ID())
			}
		}(s)
	}
	defer func() { close(stop); wg.Wait() }()

	var flushed atomic.Int32
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		target.Append("user/message", map[string]any{"id": flushed.Load()})
		st.markDirty(target.ID())
		fctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := st.Flush(fctx, target)
		cancel()
		if err != nil {
			t.Fatalf("flush %d while other sessions write: %v", flushed.Load(), err)
		}
		flushed.Add(1)
	}
	loaded, err := st.Load("target")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(loaded.Events()), len(target.Events()); got != want {
		t.Fatalf("flushed log has %d events, live has %d", got, want)
	}
}
