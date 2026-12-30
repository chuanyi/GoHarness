// typert-gateway forwarder: the dsh typert RemoteEventQueue + emit fan-out
// for the /api/remote.mux $events stream (packages/api/gateway/src/index.ts
// RemoteEventClient + RemoteEventQueue in dsh).
//
// dsh parity contract:
//   - Per-client unbounded queue (no cap, no silent drop). The
//     consumer (the WS writeLoop in stream.go) is the bottleneck —
//     when it slows, the queue grows but no frames are lost. When the
//     consumer disconnects, the queue is GC'd (dsh removes the
//     client from remoteEventClients; we just stop the consumer
//     goroutine and let Go GC the queue).
//   - Push is non-blocking (no waiting on a subscriber's slow
//     consumer). Pull is blocking until a frame is available or the
//     queue is closed.
//   - The waterfall (PublishAsk) holds a per-call waiter in a map
//     (no per-subscriber queue). The ask frame is fan-out-pushed to
//     every connected subscriber; the answer routes through
//     answerByEvent → waiter channel.
//
// Aligned with dsh RemoteEventClient + RemoteEventQueue
// (packages/api/gateway/src/index.ts:97-100, 879-911) — reimplemented
// with Go-native primitives (sync.Mutex + sync.Cond) instead of
// pulling in a deque package.
package typertgateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// RemoteEventQueue is the per-subscriber $events frame queue (dsh
// RemoteEventQueue parity). Unbounded — the consumer's writeFrame
// callback is the bottleneck and provides backpressure via TCP socket
// write blocking. Push is non-blocking; pull blocks until a frame is
// available or the queue is closed.
type RemoteEventQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	frames []json.RawMessage
	closed bool
}

// NewRemoteEventQueue constructs an empty queue. Lifetime is owned by
// the caller (typically eventForwarder.subscribers lifecycle).
func NewRemoteEventQueue() *RemoteEventQueue {
	q := &RemoteEventQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// Push appends one frame. Non-blocking; if the queue is closed the
// frame is silently dropped (the subscriber has disconnected and the
// forwarder will GC the queue — no consumer to deliver to).
func (q *RemoteEventQueue) Push(frame json.RawMessage) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.frames = append(q.frames, frame)
	q.mu.Unlock()
	q.cond.Broadcast()
}

// End marks the queue closed and wakes any blocked Iter consumer.
// Push after End is a silent no-op (no consumer to deliver to).
func (q *RemoteEventQueue) End() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.cond.Broadcast()
}

// Iter runs in a dedicated goroutine. Pulls one frame at a time and
// hands it to `yield`. yield returns nil to continue, non-nil to
// abort (typically ctx cancellation). The caller (subscriber
// goroutine in eventForwarder.Subscribe) is responsible for
// translating ctx cancellation to yield return.
//
// dsh parity (RemoteEventQueue.iterate, async generator pull):
// "while frames: yield popFront; await waiter when empty".
func (q *RemoteEventQueue) Iter(ctx context.Context, yield func(json.RawMessage) error) error {
	// Bridge ctx cancellation into cond.Broadcast. One goroutine
	// for the whole Iter lifetime; wakes any pending Wait so the
	// consumer can re-check ctx.Err() and exit.
	stopWatcher := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			q.mu.Lock()
			q.cond.Broadcast()
			q.mu.Unlock()
		case <-stopWatcher:
		}
	}()
	defer close(stopWatcher)

	for {
		q.mu.Lock()
		for len(q.frames) == 0 && !q.closed {
			if ctx.Err() != nil {
				q.mu.Unlock()
				return ctx.Err()
			}
			q.cond.Wait()
		}
		if q.closed && len(q.frames) == 0 {
			q.mu.Unlock()
			return nil
		}
		frame := q.frames[0]
		q.frames = q.frames[1:]
		q.mu.Unlock()
		if err := yield(frame); err != nil {
			return err
		}
	}
}

// eventForwarder 把 dsh RemoteEventSource + RemoteEventClient fan-out
// 翻译成订阅者异步队列：每个 subscriber 一个 RemoteEventQueue，
// 每个 subscriber 一个 goroutine 跑 Iter + 调用 caller 提供的 writeFrame
// 同步写（自带 TCP 背压）。

// askResult is the value delivered to PublishAsk waiters when the
// browser answers a waterfall event (or cancels / aborts). The
// Outcome maps to the dsh typert RemoteEventResult.outcome union.
type askResult struct {
	Outcome string // "result" | "rejected" | "aborted"
	Value   []byte // JSON-encoded result (when Outcome == "result")
	ErrMsg  string // human-readable error (when Outcome == "rejected")
}

type eventForwarder struct {
	mu          sync.Mutex
	subscribers map[*eventSubscription]struct{}

	// askMu serializes the askWaiters map; answerByEvent uses the same
	// mutex to deliver answers without blocking PublishEmit.
	askMu      sync.Mutex
	askWaiters map[string]chan askResult
}

type eventSubscription struct {
	queue      *RemoteEventQueue
	writeFrame func(json.RawMessage) error // caller-provided sync write
	cancel     context.CancelFunc          // stops the consumer goroutine
	done       chan struct{}               // closed when consumer exits
}

// Subscribe registers one consumer. The consumer is invoked in a
// dedicated goroutine that pulls frames from the returned queue and
// hands them to writeFrame. writeFrame must be safe to call from a
// single goroutine and is expected to provide its own TCP backpressure
// (e.g. blocking socket write or a Promise-serialized WS API).
//
// Returns:
//   - queue: the unbounded frame queue (Push to broadcast to this
//     subscriber). May be GC'd after Unsub.
//   - unsub: closes the queue and waits for the consumer goroutine to
//     exit. Safe to call once.
//   - done: closed when the consumer goroutine has exited (useful for
//     tests asserting shutdown order).
func (f *eventForwarder) Subscribe(writeFrame func(json.RawMessage) error) (queue *RemoteEventQueue, unsub func(), done <-chan struct{}) {
	sub := &eventSubscription{
		queue:      NewRemoteEventQueue(),
		writeFrame: writeFrame,
		done:       make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	sub.cancel = cancel
	f.mu.Lock()
	f.subscribers[sub] = struct{}{}
	f.mu.Unlock()
	go f.consume(ctx, sub)
	return sub.queue, func() {
		f.mu.Lock()
		if _, ok := f.subscribers[sub]; ok {
			delete(f.subscribers, sub)
			f.mu.Unlock()
			sub.queue.End()
			sub.cancel()
			<-sub.done
		} else {
			f.mu.Unlock()
		}
	}, sub.done
}

// consume is the per-subscriber pump goroutine. Mirrors dsh
// RemoteStreamMuxConnection.pump: pull → write → repeat until the
// queue ends or ctx cancels. writeFrame blocking = backpressure that
// throttles the producer (publishEmit) because Push itself doesn't
// block but the queue grows.
func (f *eventForwarder) consume(ctx context.Context, sub *eventSubscription) {
	defer close(sub.done)
	_ = sub.queue.Iter(ctx, func(frame json.RawMessage) error {
		if err := sub.writeFrame(frame); err != nil {
			// Write failure (TCP closed, etc.) → stop the pump; the
			// subscriber will be cleaned up by its own caller via
			// Unsub. dsh closes the socket on write failure too.
			return err
		}
		return nil
	})
}

// Publish 翻译一个 dsh legacy 帧 payload 为 emit 帧并广播给所有订阅者。
// 直接接 BroadcastFrame 的入参（type 判别联合），避免走 dsh server-
// request 信封的二次 marshal。args 是 [{sessionId, ...payload}] 的双元素
// 组——匹配 dsh eventListener 接 cordis 'session/event' 的展开形态。
func (f *eventForwarder) Publish(payload map[string]interface{}) {
	evtType, _ := payload["type"].(string)
	if evtType == "" {
		return
	}
	args := []interface{}{}
	if sid, ok := payload["sessionId"].(string); ok {
		args = append(args, sid)
	}
	args = append(args, payload)
	f.publishEmit(evtType, args)
}

// PublishEmit publishes a pre-formed emit frame with the given event name
// and positional args — for events whose arg shape is not the legacy
// [sessionId, payload] form (e.g. api-session/status's [sessionId,
// running:bool] per dsh session-controller/src/index.ts:142-144).
// Mirrors api-remotes RemoteEventEmitFrame:
//
//	{type:"emit", event:"<event>", args:[...]}
func (f *eventForwarder) PublishEmit(event string, args []interface{}) {
	if event == "" {
		return
	}
	f.publishEmit(event, args)
}

// publishEmit is the internal fan-out (shared by Publish and PublishEmit).
// dsh parity (index.ts:447-455 broadcastRemoteEvent): for every
// connected client, push the wire frame to the client's queue. No
// silent drop — the queue is unbounded; backpressure comes from the
// per-subscriber consumer's writeFrame blocking.
func (f *eventForwarder) publishEmit(event string, args []interface{}) {
	emit := map[string]interface{}{
		"type":  "emit",
		"event": event,
		"args":  args,
	}
	raw, err := json.Marshal(emit)
	if err != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for sub := range f.subscribers {
		sub.queue.Push(raw)
	}
}

// DefaultAskTimeout bounds one waterfall ask: long enough to cover
// human-review latency but short enough to surface a real failure
// before the LLM turn stalls indefinitely. dsh has no such bound (an ask
// lives until its signal aborts); hosts whose answerers are
// asynchronous humans raise it with SetAskTimeout.
const DefaultAskTimeout = 5 * time.Minute

var askTimeoutNs atomic.Int64

func init() { askTimeoutNs.Store(int64(DefaultAskTimeout)) }

// SetAskTimeout sets the process-wide waterfall ask timeout; d <= 0
// means asks wait until answered or their context is canceled.
func SetAskTimeout(d time.Duration) { askTimeoutNs.Store(int64(d)) }

// AskTimeout reports the current waterfall ask timeout (<= 0: none).
func AskTimeout() time.Duration { return time.Duration(askTimeoutNs.Load()) }

// PublishAsk publishes a waterfall ask frame on the $events stream
// and waits for the matching result on $events/result. The wire
// shape mirrors dsh typert RemoteEventAskFrame:
//
//	{type: "waterfall", event: "<event>", eventId: "<id>",
//	 agentId: "<id>", request: <args[0]>}
//
// The browser's answerer (ui-user-questions for the dsh web-frontend)
// resolves the question, then sends a RemoteEventResult frame on the
// $events/result stream. answerByEvent routes the result to this
// caller's channel. Timeout, cancel, or unknown-eventId returns an
// error.
//
// Mirrors dsh typert `ctx.remote.ask('user-questions/request', [request])`.
//
// dsh parity: ask frames are fanned out to ALL connected subscribers
// (no per-attempt targeting — dsh assumes one FE is the active
// answerer; the waterfall key in the request field disambiguates).
func (f *eventForwarder) PublishAsk(ctx context.Context, event string, args []interface{}) (json.RawMessage, error) {
	if event == "" {
		return nil, fmt.Errorf("forwarder: empty event name")
	}
	eventID := mintAskID()
	ch := make(chan askResult, 1)
	f.askMu.Lock()
	f.askWaiters[eventID] = ch
	f.askMu.Unlock()
	defer func() {
		f.askMu.Lock()
		delete(f.askWaiters, eventID)
		f.askMu.Unlock()
	}()

	askFrame := map[string]interface{}{
		"type":    "waterfall",
		"event":   event,
		"eventId": eventID,
	}
	if len(args) > 0 {
		askFrame["request"] = args[0]
		// dsh typert-bridge carries the agent scope on the frame so
		// the browser can route to the right listener. For our
		// go-harness waterfall (single-listener), the agentId is
		// informational; emit it when args carries one.
		if len(args) > 1 {
			askFrame["agentId"] = args[1]
		}
	}
	raw, err := json.Marshal(askFrame)
	if err != nil {
		return nil, fmt.Errorf("forwarder: marshal ask: %w", err)
	}
	// Fan out to every connected subscriber (no silent drop — each
	// subscriber's RemoteEventQueue is unbounded).
	f.mu.Lock()
	for sub := range f.subscribers {
		sub.queue.Push(raw)
	}
	f.mu.Unlock()

	timeout := AskTimeout()
	var deadline time.Time
	var expired <-chan time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case r := <-ch:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return nil, context.DeadlineExceeded
		}
		switch r.Outcome {
		case "result":
			return r.Value, nil
		case "rejected":
			return nil, fmt.Errorf("forwarder: ask rejected: %s", r.ErrMsg)
		default:
			return nil, fmt.Errorf("forwarder: ask aborted (outcome=%s)", r.Outcome)
		}
	case <-expired:
		return nil, fmt.Errorf("forwarder: ask %s timed out after %s", event, timeout)
	case <-ctx.Done():
		return nil, fmt.Errorf("forwarder: ask %s canceled: %w", event, ctx.Err())
	}
}

// answerByEvent delivers a browser-side result to the matching
// PublishAsk waiter. The eventID matches the one PublishAsk put on
// the ask frame. Returns false when no waiter exists (stale answer,
// timeout, or unknown eventId — dsh accepts silently).
func (f *eventForwarder) answerByEvent(eventID string, result askResult) bool {
	if eventID == "" {
		return false
	}
	f.askMu.Lock()
	ch, ok := f.askWaiters[eventID]
	delete(f.askWaiters, eventID) // Claim once before the receiver resumes.
	f.askMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- result:
		return true
	default:
		return false
	}
}

// AnswerEvent is the public entry for the $events/result stream
// handler to deliver browser-side waterfall results. Returns true
// when a matching PublishAsk waiter was found and delivered.
func (f *eventForwarder) AnswerEvent(eventID string, outcome string, value []byte, errMsg string) bool {
	if outcome == "result" && errMsg != "" {
		return false
	}
	return f.answerByEvent(eventID, askResult{
		Outcome: outcome,
		Value:   value,
		ErrMsg:  errMsg,
	})
}

// AskWaiterCount returns the number of pending ask waiters (test
// hook).
func (f *eventForwarder) AskWaiterCount() int {
	f.askMu.Lock()
	defer f.askMu.Unlock()
	return len(f.askWaiters)
}

// Avoid replay across server restarts.
func mintAskID() string { return "srv-ask-" + rand.Text() }

// globalEventForwarder is the process-singleton forwarder used by
// gatewayServeWS to broadcast cordis-event-driven frames on the new
// /api/remote.mux $events endpoint. apiproxy's wireEvents() also calls
// GlobalEventForwarder().Publish to mirror mux-hub broadcasts onto the
// new transport.
var globalEventForwarder = NewEventForwarder()

// GlobalEventForwarder returns the singleton, so apiproxy and the gateway
// stream goroutine share one subscription pool.
func GlobalEventForwarder() *eventForwarder { return globalEventForwarder }

// NewEventForwarder constructs an empty forwarder.
func NewEventForwarder() *eventForwarder {
	return &eventForwarder{
		subscribers: map[*eventSubscription]struct{}{},
		askWaiters:  map[string]chan askResult{},
	}
}
