// typert-gateway events: the typed-payload broadcaster for stream-mode
// Remote subscribers (session/follow, workspace/follow, session/control).
//
// dsh parity (packages/api/gateway/src/stream-server.ts RemoteStreamMuxConnection
// + index.ts broadcastRemoteEvent + RemoteEventQueue): the new web
// frontend consumes frames via /api/remote.mux typed stream endpoints;
// each stream consumer (session/follow handler in
// controllers/session-controller/stream.go, workspace/follow in
// controllers/workspace-controller/stream.go, session/control in
// controllers/session-controller/stream.go) calls HostFrameSubscribe()
// to receive frames on a per-stream buffered channel (cap 1024). The
// broadcaster blocks on a full subscriber buffer (proper backpressure;
// producer slows to consumer pace).
//
// The pre-Typert legacy /api/events.mux + /api/events.host SSE/WS
// endpoints (previously served by Hub.clients) were removed in commit
// 4 — the dsh repo has no equivalent paths, and grep confirms
// go-harness web-frontend never consumes them.
package typertgateway

import (
	"encoding/json"
	"sync"
	"sync/atomic"
)

// 下行帧类型（dsh api/events.ts 帧联合的 type 判别）。
const (
	FrameSessionEvent      = "session/event"
	FrameSessionSubscribed = "session/subscribed"
	FrameSessionAdded      = "host/session-added"
	FrameSessionRemoved    = "host/session-removed"
	FrameApprovalAsked     = "approval/requested"
	FrameApprovalResolved  = "approval/resolved"
	FrameWorkspaceChanged  = "host/workspace-changed"
	FrameWorkspaceRemoved  = "host/workspace-removed"
	FrameWorkspaceOrder    = "host/workspace-order-changed"
	FrameArchivedChanged   = "host/archived-sessions-changed"
	FrameStreamError       = "stream/error"
)

// hostFrameSubscribers：所有订阅 host 帧的 channel 集合。
// HostFrameSubscribe 注册订阅；PublishHostFrame 广播。
// 单写者路径（PublishHostFrame）持锁；订阅者读 map 也需锁。
var (
	hostFrameMu     sync.Mutex
	hostFrameSubs   = map[*hostFrameSub]struct{}{}
	hostFrameNextID atomic.Uint64
)

type hostFrameSub struct {
	id uint64
	ch chan json.RawMessage
}

// HostFrameSubscribe registers one host-frame subscriber and returns
// the buffered channel + unsubscribe function. Frame = payload's
// JSON bytes (no server-request envelope; the stream consumer
// dispatches on payload["type"]).
func HostFrameSubscribe() (<-chan json.RawMessage, func()) {
	return hostFrameSubscribe()
}

func hostFrameSubscribe() (<-chan json.RawMessage, func()) {
	sub := &hostFrameSub{
		id: hostFrameNextID.Add(1),
		ch: make(chan json.RawMessage, 1024),
	}
	hostFrameMu.Lock()
	hostFrameSubs[sub] = struct{}{}
	hostFrameMu.Unlock()
	return sub.ch, func() {
		hostFrameMu.Lock()
		if _, ok := hostFrameSubs[sub]; ok {
			delete(hostFrameSubs, sub)
			close(sub.ch)
		}
		hostFrameMu.Unlock()
	}
}

// PublishHostFrame fans one typed payload out to every active stream-mode
// Remote subscriber (session/follow, workspace/follow, session/control).
//
// dsh parity (packages/api/gateway/src/stream-server.ts:RemoteStreamMuxConnection.pump):
// the broadcaster never drops frames — it blocks when a subscriber's
// channel is full (proper backpressure; producer slows to consumer pace).
// Subscribers see the raw payload map (no server-request envelope), and
// the stream consumer (stream.go in each controller) dispatches on
// payload["type"] ("event" | "projection" | "jobs" | "assistant-stream").
//
// Why blocking (no `default:`) matters (2026-09-17 final-assistant-message bug):
// silent-drop lets the FE's ClientAssistantStream.acceptFrame see a
// gap in assistant-stream chunk indices. acceptFrame rebaselines on
// the first gap (`frame.index !== attempt.nextIndex`), which triggers
// events.restart() in client/sessions/session.ts and re-fetches the
// durable log. With many gaps per attempt, the FE flaps between
// streams, the durable re-fetch races against the final assistant/message
// settlement, and the final message never commits to the conversation
// panel. Blocking send makes drops impossible → no gap → settlement
// publishes on the first end frame.
//
// Buffer cap 64 → 1024 (16×) to absorb worst LLM burst (~250 chunks
// in a tight window) plus headroom.
func PublishHostFrame(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	hostFrameMu.Lock()
	defer hostFrameMu.Unlock()
	for sub := range hostFrameSubs {
		sub.ch <- raw
	}
}
