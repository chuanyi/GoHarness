package agentloop

import (
	"context"
	"sync"
	"time"

	"go-harness/util/losslessjson"
)

// RequestContextEvent is the durable route-metadata event (dsh
// `request/context`): provider, model, and the advertised context window
// of the route the next request uses. token-meter's contextPressure unit
// reads its window as the occupancy denominator.
const RequestContextEvent = "request/context"

// resolveContextWindowTimeout bounds one catalog lookup; a slow or failing
// adapter only drops the optional window.
const resolveContextWindowTimeout = 5 * time.Second

// requestContextTracker remembers the newest logged request/context of one
// session and the context windows already resolved per route.
type requestContextTracker struct {
	mu      sync.Mutex
	loaded  bool
	last    map[string]any
	windows map[string]int // provider + "\x00" + model -> window (0 = none)
}

// requestContextOf reads the provider / model / contextWindow triple of a
// request/context event's data.
func requestContextOf(data any) map[string]any {
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]any{"provider": m["provider"], "model": m["model"]}
	if w, ok := losslessjson.Int(m["contextWindow"]); ok {
		out["contextWindow"] = w
	}
	return out
}

func sameRequestContext(a, b map[string]any) bool {
	if a == nil || b == nil {
		return false
	}
	return a["provider"] == b["provider"] && a["model"] == b["model"] && a["contextWindow"] == b["contextWindow"]
}

// logRequestContext appends request/context before a model request when the
// route's provider, model, or context window differs from the newest
// logged one (dsh ReactLoopAgent request assembly: session.requestContext()
// comparison). The context window comes from the adapter's exact model
// metadata and is omitted when the route advertises none.
func (a *ReactLoopAgent) logRequestContext(ctx context.Context, provider, model string) {
	t := &a.requestContext
	t.mu.Lock()
	if !t.loaded {
		// A resumed or forked log carries its own newest record.
		events := a.sess.Events()
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Type == RequestContextEvent {
				t.last = requestContextOf(events[i].Data)
				break
			}
		}
		t.loaded = true
	}
	key := provider + "\x00" + model
	window, known := t.windows[key]
	t.mu.Unlock()
	if !known && a.llmrt != nil {
		rctx, cancel := context.WithTimeout(ctx, resolveContextWindowTimeout)
		info, err := a.llmrt.ResolveModelInfo(rctx, provider, model)
		cancel()
		if err == nil && info.Context != nil && info.Context.ContextWindow > 0 {
			window = info.Context.ContextWindow
		}
		if err == nil || ctx.Err() == nil {
			t.mu.Lock()
			if t.windows == nil {
				t.windows = map[string]int{}
			}
			t.windows[key] = window
			t.mu.Unlock()
		}
	}
	next := map[string]any{"provider": provider, "model": model}
	if window > 0 {
		next["contextWindow"] = window
	}
	t.mu.Lock()
	same := sameRequestContext(t.last, next)
	if !same {
		t.last = next
	}
	t.mu.Unlock()
	if same {
		return
	}
	a.sess.Append(RequestContextEvent, next)
}
