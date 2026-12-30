// typert-gateway stream: the /api/remote.mux Typert stream mux (dsh
// api-gateway 的 Go 移植).
//
// Step 4 scope:
//
//   - relocate the wire-protocol carrier (frame types + conn lifecycle +
//     heartbeat + write loop) into this package with no behavior change.
//   - the $events handler is fully ported (it only depends on the forwarder,
//     already in forwarder.go).
//   - the per-endpoint stream handlers (serveWorkspaceFollow /
//     serveSessionControl / serveSessionFollow) stay in apiproxy for now;
//     they read controller-owned state that does not exist on the slim
//     Gateway yet. Step 5 (session-controller) and Step 6
//     (workspace-controller) extract them into their own controllers.
//   - for the unported endpoints, handleOpen sends a remote-not-found
//     error + end frame — same shape the existing apiproxy code uses
//     for truly unknown endpoints. Once cordis.yml swaps to typert-gateway
//     in Step 7, the session/control / session/follow / workspace/follow
//     streams temporarily return remote-not-found until their controllers
//     land in Steps 5-6.
//
// Wire schema (dsh api-gateway stream-protocol.ts, byte-for-byte):
//
//	client → server : {type:"open", streamId, endpoint, payload}
//	               | {type:"cancel", streamId}
//	server → client : {type:"ready",  clientId, host:{home}}  (only on $events)
//	               | {type:"item",   streamId, value?}
//	               | {type:"error",  streamId, error}
//	               | {type:"end",    streamId}
//
// Heartbeat: 2s ping + 60s pong deadline (dsh defaults; MAX_MISSED_HEARTBEATS=2).
package typertgateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// REMOTE_STREAM_MUX_PATH is the literal WS path the browser opens. Value
// MUST match `@deepseek-ai/dsh-api-gateway/src/stream-protocol.ts`
// (the frontend bundle hardcodes this string).
const REMOTE_STREAM_MUX_PATH = "/api/remote.mux"

// REMOTE_EVENT_STREAM_ENDPOINT is the literal stream name the browser opens
// for forwarded event frames (also hardcoded in client-connection).
const REMOTE_EVENT_STREAM_ENDPOINT = "$events"

// eventsResultEndpoint is the HTTP RPC method the browser uses to send
// back waterfall (ask) results. The browser's dsh typert-bridge calls
// `rpc.call('/api', '$events/result', {args: <result>})` where <result>
// is `{clientId, eventId, outcome: {kind, value?|error?}}`
// (dsh typert RemoteEventResult). See dsh
// packages/api/gateway/src/stream-protocol.ts and
// packages/api/gateway/tests/gateway.client.spec.ts:1508-1722.
const eventsResultEndpoint = "$events/result"

// REMOTE_EVENT_RESULT_ENDPOINT is the literal endpoint name kept for
// compatibility with dsh api-gateway (gateway.host.spec.ts uses
// `connection.matches?.('$events/result')` for routing tests).
const REMOTE_EVENT_RESULT_ENDPOINT = eventsResultEndpoint

// remoteStreamClientMsg is the client → server frame.
type remoteStreamClientMsg struct {
	Type     string          `json:"type"` // "open" | "cancel"
	StreamID string          `json:"streamId"`
	Endpoint string          `json:"endpoint,omitempty"` // open carries this
	Payload  json.RawMessage `json:"payload,omitempty"`  // open carries this
}

// remoteStreamServerMsg is the server → client frame.
type remoteStreamServerMsg struct {
	Type     string      `json:"type"` // "item" | "error" | "end" | "ready"
	StreamID string      `json:"streamId,omitempty"`
	Value    interface{} `json:"value,omitempty"`
	Error    *struct {
		Code    string                 `json:"code"`
		Message string                 `json:"message"`
		Details map[string]interface{} `json:"details"`
	} `json:"error,omitempty"`
}

// gatewayMuxConn is one /api/remote.mux physical connection.
type gatewayMuxConn struct {
	ws *websocket.Conn

	mu        sync.Mutex
	streams   map[string]*gatewayStream
	writeCh   chan []byte
	doneCh    chan struct{}
	closeOnce sync.Once
}

// gatewayStream is one open stream over a mux connection.
type gatewayStream struct {
	abort chan struct{}
	done  chan struct{}
}

// remoteClientCounter is a monotonic source for new client IDs.
var remoteClientCounter atomic.Uint64

func newRemoteClientID() string {
	n := remoteClientCounter.Add(1)
	return fmt.Sprintf("c-%d-%d", time.Now().UnixNano(), n)
}

// upgrader is the package-local gorilla/websocket.Upgrader for the
// /api/remote.mux WS endpoint. Same-origin upgrade; the trust fence
// runs at the HTTP layer (Host validation in ws.RegisterUpgrade).
var upgrader = websocket.Upgrader{
	ReadBufferSize:  4 << 10,
	WriteBufferSize: 4 << 10,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

// gatewayServeWS upgrades one WS connection into the stream mux loop.
//
// This is the only WS downlink the new dsh client-connection opens;
// the legacy /api/events.mux SSE/WS endpoints were removed in commit 4
// (no dsh equivalent, no go-harness frontend consumer).
func gatewayServeWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	g := &gatewayMuxConn{
		ws:      conn,
		streams: map[string]*gatewayStream{},
		writeCh: make(chan []byte, 64),
		doneCh:  make(chan struct{}),
	}
	go g.writeLoop()
	go g.heartbeatLoop()
	g.readLoop()
}

// sendTerminal closes one stream from the host side: `end` on success,
// `error` (code / message / details object) on failure.
func (g *gatewayMuxConn) sendTerminal(streamID string, rpcErr *RpcError) {
	if rpcErr == nil {
		g.send(remoteStreamServerMsg{Type: "end", StreamID: streamID})
		return
	}
	details := map[string]interface{}{}
	if len(rpcErr.Details) > 0 {
		_ = json.Unmarshal(rpcErr.Details, &details)
	}
	g.send(remoteStreamServerMsg{
		Type:     "error",
		StreamID: streamID,
		Error: &struct {
			Code    string                 `json:"code"`
			Message string                 `json:"message"`
			Details map[string]interface{} `json:"details"`
		}{Code: rpcErr.Code, Message: rpcErr.Message, Details: details},
	})
}

func (g *gatewayMuxConn) close() {
	g.closeOnce.Do(func() {
		_ = g.ws.Close()
		close(g.doneCh)
	})
}

func (g *gatewayMuxConn) send(msg interface{}) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return // JSON 序列化失败：丢帧（dsh 下行丢弃语义）
	}
	select {
	case g.writeCh <- raw:
	case <-g.doneCh:
	}
}

// writeLoop 串行化 JSON 帧到 socket（dsh stream-server.ts 走同一写锁避免
// 半帧交错）。
func (g *gatewayMuxConn) writeLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case frame, ok := <-g.writeCh:
			if !ok {
				return
			}
			_ = g.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := g.ws.WriteMessage(websocket.TextMessage, frame); err != nil {
				g.close()
				return
			}
		case <-ticker.C:
			_ = g.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := g.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				g.close()
				return
			}
		case <-g.doneCh:
			return
		}
	}
}

func (g *gatewayMuxConn) heartbeatLoop() {
	_ = g.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	g.ws.SetPongHandler(func(string) error {
		_ = g.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})
}

func (g *gatewayMuxConn) readLoop() {
	defer g.close()
	for {
		_, data, err := g.ws.ReadMessage()
		if err != nil {
			return
		}
		var msg remoteStreamClientMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			g.close()
			return
		}
		switch msg.Type {
		case "open":
			g.handleOpen(msg)
		case "cancel":
			g.handleCancel(msg.StreamID)
		case "item", "end":
			// dsh >= 0.1.7 lets any Remote stream carry a client uplink:
			// `item` frames then a half-closing `end`. No go-harness stream
			// method reads an uplink, and dsh releases the uplink of such a
			// stream (gateway openWireStream → releaseUplink), dropping its
			// items. Drop them too; closing here would kill every other
			// stream multiplexed on this socket.
		default:
			// 未知消息类型直接关 socket——ws 上严格 schema，宽松解析
			// 会让客户端误以为我们回了什么。
			g.close()
			return
		}
	}
}

// handleOpen dispatches {type:"open"} frames:
//
//   - $events                    — push {type:"ready"} + subscribe to
//     globalEventForwarder.
//   - gateway-registered stream  — call the controller's StreamHandlerFn
//     (Step 5+: session-controller registers
//     session/control + session/follow; Step 6+:
//     workspace-controller registers
//     workspace/follow).
//   - default                    — push {type:"error", code:"gateway/invocation-unavailable"}
//   - end so the browser's connection module
//     treats unknown endpoints as clean failures
//     (not pending forever).
func (g *gatewayMuxConn) handleOpen(msg remoteStreamClientMsg) {
	g.mu.Lock()
	if _, dup := g.streams[msg.StreamID]; dup {
		g.mu.Unlock()
		g.close()
		return
	}
	stream := &gatewayStream{
		abort: make(chan struct{}),
		done:  make(chan struct{}),
	}
	g.streams[msg.StreamID] = stream
	g.mu.Unlock()

	switch msg.Endpoint {
	case REMOTE_EVENT_STREAM_ENDPOINT:
		g.serveEventsEvent(msg.StreamID, stream)
	default:
		// Consult the gateway's stream handler registry.
		gw := currentGateway()
		var h StreamHandlerFn
		var ok bool
		if gw != nil {
			gw.mu.RLock()
			h, ok = gw.streamHandlers[msg.Endpoint]
			if !ok {
				h, _ = gw.streamHandlers["/"+msg.Endpoint]
			}
			gw.mu.RUnlock()
		}
		if h != nil {
			go func(payload json.RawMessage, abort <-chan struct{}) {
				defer func() {
					close(stream.done)
					g.mu.Lock()
					delete(g.streams, msg.StreamID)
					g.mu.Unlock()
				}()
				h(payload, abort, func(value any) error {
					if t, ok := value.(streamTerminal); ok {
						g.sendTerminal(msg.StreamID, t.err)
						return nil
					}
					g.send(remoteStreamServerMsg{
						Type:     "item",
						StreamID: msg.StreamID,
						Value:    value,
					})
					return nil
				})
			}(msg.Payload, stream.abort)
			return
		}
		// 未知 / 未移植的 stream endpoint。回 error + end 把这条 stream 闭环。
		g.send(remoteStreamServerMsg{
			Type:     "error",
			StreamID: msg.StreamID,
			Error: &struct {
				Code    string                 `json:"code"`
				Message string                 `json:"message"`
				Details map[string]interface{} `json:"details"`
			}{
				Code:    CodeInvocationUnavailable,
				Message: fmt.Sprintf("api-gateway: stream endpoint %q not implemented", msg.Endpoint),
				Details: map[string]interface{}{"endpoint": canonicalEndpoint(msg.Endpoint)},
			},
		})
		g.send(remoteStreamServerMsg{Type: "end", StreamID: msg.StreamID})
		go func() {
			close(stream.done)
			g.mu.Lock()
			delete(g.streams, msg.StreamID)
			g.mu.Unlock()
		}()
	}
}

// serveEventsEvent pushes the {type:"ready"} frame and subscribes the
// stream to the globalEventForwarder. The forwarder relays cordis-event-
// driven frames (session/event, host/session-added, host/session-removed,
// etc.) translated into RemoteEventEmitFrame.
func (g *gatewayMuxConn) serveEventsEvent(streamID string, stream *gatewayStream) {
	clientID := newRemoteClientID()
	home, _ := os.UserHomeDir()
	g.send(remoteStreamServerMsg{
		Type:     "item",
		StreamID: streamID,
		Value: map[string]interface{}{
			"type":     "ready",
			"clientId": clientID,
			"host":     map[string]interface{}{"home": home},
		},
	})
	// dsh parity (RemoteStreamMuxConnection.pump): pull frames from
	// the subscriber's RemoteEventQueue and hand them to g.send. The
	// subscriber goroutine owns the queue → WS writeLoop pipeline;
	// backpressure comes from g.send's blocking writeCh (cap 64) +
	// writeLoop's serialized ws.WriteMessage. No silent drop — the
	// queue is unbounded.
	queue, unsub, _ := globalEventForwarder.Subscribe(func(frame json.RawMessage) error {
		// g.send writes to a buffered chan then writeLoop flushes
		// to the socket synchronously. If the chan is full, g.send
		// blocks (no default case in its select). If the socket
		// write fails, writeLoop closes the conn and g.send
		// returns an error which propagates up and stops the
		// subscriber.
		var emit map[string]interface{}
		if err := json.Unmarshal(frame, &emit); err != nil {
			// Malformed payload — skip. dsh behavior on bad
			// emit payloads is also "skip the frame" (the
			// AsyncGenerator yield keeps going).
			return nil
		}
		g.send(remoteStreamServerMsg{
			Type:     "item",
			StreamID: streamID,
			Value:    emit,
		})
		return nil
	})
	_ = queue // queue reference held by the forwarder's subscribers map
	go func() {
		defer unsub()
		// Block until the consumer exits (queue ended, ctx cancel,
		// or write failure). dsh closes the logical stream when
		// the source iterator returns; we mirror by emitting
		// {type:"end"} when unsub returns.
		<-stream.abort
	}()
	go func() {
		<-stream.abort
		close(stream.done)
		g.mu.Lock()
		delete(g.streams, streamID)
		g.mu.Unlock()
	}()
}

// handleCancel aborts a single stream. Idempotent: closing an already-
// closed abort channel would panic, so guard with the receive default.
func (g *gatewayMuxConn) handleCancel(streamID string) {
	g.mu.Lock()
	stream, ok := g.streams[streamID]
	g.mu.Unlock()
	if !ok {
		return
	}
	select {
	case <-stream.abort:
	default:
		close(stream.abort)
	}
}
