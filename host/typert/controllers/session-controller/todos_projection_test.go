package sessioncontroller

// Regression test for the todos projection's view→nil transition.
// session-projection/registry.go drive() used to set cell.currView
// to nil before the comparison, then compare the freshly-computed
// nil view against nil — so the `turn/start` event that clears
// the todos list never fired an OnChanged broadcast. The upstream
// drive() fix (registry.go: drive keeps the pre-reset view as
// prevView and compares against it) covers todos as well; this
// test pins the todos-specific contract so a future drift in
// either side surfaces here.

import (
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/todo"
)

// TestTodosProjection_TurnStartClearsToNilAndBroadcasts drives a
// todo/write followed by a turn/start and asserts the OnChanged
// listener fires twice — once for the populated view, once for
// the nil view (clear on turn/start). The bug was the second
// notification being swallowed.
func TestTodosProjection_TurnStartClearsToNilAndBroadcasts(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	if _, err := ctx.Plugin(sessionproj.Plugin(), nil); err != nil {
		t.Fatalf("mount session-projection: %v", err)
	}
	reg, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		t.Fatal("sessionProjections not provided")
	}
	if _, err := reg.Register(todosProjectionDef()); err != nil {
		t.Fatalf("Register todos: %v", err)
	}

	sess := store.Prepare("todos_session", session.PrepareOptions{})

	var (
		mu        sync.Mutex
		notified  int
		lastValue any
		lastKey   string
	)
	reg.OnChanged(func(_ *session.Session, key string, value any, _ int64) {
		if key != "todos" {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		notified++
		lastKey = key
		lastValue = value
	})

	// 1) todo/write with a populated list — View becomes the list.
	sess.Append(todo.WriteEventType, map[string]any{
		"todos": []any{
			map[string]any{"content": "first", "status": "pending"},
		},
	})
	// 2) turn/start — View must transition to nil and fire OnChanged.
	sess.Append("turn/start", map[string]any{})

	mu.Lock()
	defer mu.Unlock()
	if notified != 2 {
		t.Fatalf("OnChanged fired %d times, want 2 (write + turn/start)", notified)
	}
	if lastKey != "todos" {
		t.Errorf("last key = %q, want todos", lastKey)
	}
	if lastValue != nil {
		t.Errorf("last value after turn/start = %v, want nil", lastValue)
	}
}
