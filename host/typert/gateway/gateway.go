// typert-gateway gateway: the wire-protocol carrier. Provides:
//
//   - POST /api/<method>    unary RpcMethod dispatch (Handler).
//   - POST /api/respond     client-response lane.
//   - /api/events.mux       legacy session-event downlink (SSE + WS).
//   - /api/events.host      legacy host-event downlink (SSE + WS).
//   - /api/remote.mux       Typert stream mux (Step 3 ships a minimal stub
//     that handles only $events; the full gateway
//     mux is in stream.go and lands in Step 4).
//
// Step 3 scope:
//   - relocate apiproxy's Gateway struct (wire fields only — controller
//     fields are owned by their controllers in Steps 5-6) plus the /api/
//     Handler / Mount / Plugin() entry points.
//   - the Plugin() registers no controllers yet (Step 5-6 will call
//     g.Register for each) and skips wireEvents (Step 5) +
//     installWebApprovalDecider (Step 5); those stay in apiproxy for now
//     so the existing serve mode is unaffected until Step 7 swaps
//     cordis.yml to typert-gateway.
//
// Aligned with dsh @deepseek-ai/dsh-typert-gateway.
package typertgateway

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/session"
	sessionpersistence "go-harness/core/session-persistence"
	projcache "go-harness/core/session-projection-cache"
	"go-harness/core/storage-domain"
	"go-harness/infra/httpserver"
)

// Gateway is the wire-protocol carrier. The struct holds the carrier fields
// only; per-controller state (workspace records, session index, settings
// exposed namespaces, llm runtime, agent registry) lives in the controllers
// themselves (Step 5+).
type Gateway struct {
	ctx *cordis.Context
	ws  *httpserver.Server

	mu             sync.RWMutex
	methods        map[string]Handler
	streamHandlers map[string]StreamHandlerFn
	trusted        map[string]bool

	// methodSpecs records the JSON-tag parameter field names for every
	// method registered via RegisterTyped[T], keyed by canonical slash
	// form (session/create). Populated at registration time via reflection
	// on T; consumed by the contract_dump build-tag test to populate
	// build/go-harness-contract.json parameters:[...] so wire-diff.mjs can
	// compare the Go request shape against the dsh zod schema field set.
	//
	// Plain Register(method, h) callers don't populate this map — their
	// method appears in Methods() with parameters:[]. The contract diff
	// then reflects the legacy-shape handler status.
	methodSpecs map[string][]string
}

// currentGatewayPtr is read by the /api/remote.mux stream handler when it
// needs to look up controller-owned state. Step 4+ will replace this with
// a typed registry accessor once the stream handlers move to controllers.
var currentGatewayPtr atomic.Pointer[Gateway]

// currentGateway returns the most recently mounted gateway instance, or
// nil if no Plugin() has run yet.
func currentGateway() *Gateway { return currentGatewayPtr.Load() }

// New builds a fresh Gateway. Plugin() is the canonical entry point;
// New is exposed for tests that want to construct a gateway directly.
func New(ctx *cordis.Context, ws *httpserver.Server) *Gateway {
	g := &Gateway{
		ctx:         ctx,
		ws:          ws,
		methods:     map[string]Handler{},
		trusted:     map[string]bool{},
		methodSpecs: map[string][]string{},
	}
	g.registerBuiltinMethods()
	return g
}

// registerBuiltinMethods installs handlers that always belong to
// the gateway (independent of any controller mounting). The
// modern dsh client-connection calls $events/result as a regular
// HTTP RPC (gateway-stream.host.spec.ts:1121) to deliver
// waterfall answers back to PublishAsk waiters — that endpoint
// is part of the gateway's own contract, not a controller.
func (g *Gateway) registerBuiltinMethods() {
	g.Register(eventsResultEndpoint, g.handleEventsResult)
}

// NewForTest builds a Gateway without an httpserver binding — the
// only callers are unit tests that drive handlers via the registry
// directly. The /api/remote.mux WS handler that touches `g.ws`
// will panic, but the controller paths we test here (Register +
// Handler) work without it.
func NewForTest(ctx *cordis.Context) *Gateway {
	g := &Gateway{
		ctx:         ctx,
		methods:     map[string]Handler{},
		trusted:     map[string]bool{},
		methodSpecs: map[string][]string{},
	}
	g.registerBuiltinMethods()
	return g
}

// SimulateClientRequest drives one registered method as if a client
// had posted a request envelope. The payload is the raw JSON body
// the handler would receive. This is the test entry for unary RPCs
// that don't need to round-trip through the http handler. The
// response is discarded — tests observe side effects via the
// test recorder or pending registry.
func (g *Gateway) SimulateClientRequest(method string, payload any) {
	raw, _ := json.Marshal(payload)
	g.mu.RLock()
	h, ok := g.methods[method]
	g.mu.RUnlock()
	if !ok {
		return
	}
	_, _ = h(g.ctx, raw)
}

// LookupHandler returns the registered Handler for one method, or
// (nil, false) if no such method is registered. Used by in-process
// tests that want to drive a registered handler without going
// through HTTP; production code should call .Handler (the http
// route).
func (g *Gateway) LookupHandler(method string) (Handler, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	h, ok := g.methods[method]
	return h, ok
}

// EncodeValue marshals an arbitrary value to JSON for handler
// round-trip callers that compare the handler's return value
// against a typed struct.
func EncodeValue(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// Register installs one unary method. Both `a.b` and `a/b` are stored as
// aliases, since go-harness callsites use dot form (session.create) while
// the new web-dist connection module uses slash form (session/create) and
// ws requests may arrive at either.
func (g *Gateway) Register(method string, h Handler) {
	dot := strings.ReplaceAll(method, "/", ".")
	slash := strings.ReplaceAll(method, ".", "/")
	g.mu.Lock()
	g.methods[method] = h
	g.methods[dot] = h
	g.methods[slash] = h
	g.mu.Unlock()
}

// Methods returns the canonical RPC method names registered on this gateway,
// deduped by handler pointer (Register stores each handler under canonical /
// dot / slash forms) and normalized to slash form ("session/create", not
// "session.create"). Used by the contract_dump build-tag test to produce
// go-harness-contract.json for scripts/wire-diff.mjs.
func (g *Gateway) Methods() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	// Dedup by the *canonical slash form* of the method name, not by handler
	// pointer. Register stores every handler under three aliases (canonical
	// + dot + slash) — those three keys all map to the same handler pointer,
	// and we want to keep exactly one of them. But Go's compiler also merges
	// closures with identical bodies (same code address), so two genuinely
	// distinct handlers can share a pointer; deduping on pointer would drop
	// the second. Deduping on the normalized slash form of the key avoids
	// that: each Register call contributes exactly one slash form per alias
	// triple, so each unique slash form is one distinct method. (Discovered
	// while investigating why settings.describe + settings.openDocument were
	// missing from the contract dump — both RegisterTyped[T] wrappers closed
	// over an empty T struct and got identical code pointers.)
	seen := make(map[string]bool)
	out := make([]string, 0, len(g.methods))
	for k := range g.methods {
		slash := strings.ReplaceAll(k, ".", "/")
		if seen[slash] {
			continue
		}
		seen[slash] = true
		out = append(out, slash)
	}
	sort.Strings(out)
	return out
}

// MethodSpecs returns the JSON-tag parameter field names for every method
// registered via RegisterTyped[T]. The returned map is keyed by canonical
// slash form (session/create). Methods registered via plain Register() do
// NOT appear in this map — they have unknown shape, so the contract diff
// records parameters:[] for them.
//
// The contract_dump build-tag test consumes this alongside Methods() so the
// wire-diff schema sees the Go request shape flat-parallel with the dsh
// zod schema's inner field list.
func (g *Gateway) MethodSpecs() map[string][]string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make(map[string][]string, len(g.methodSpecs))
	for k, v := range g.methodSpecs {
		copied := make([]string, len(v))
		copy(copied, v)
		out[k] = copied
	}
	return out
}

// LookupStream returns the registered stream handler for an endpoint
// (any of the alias forms RegisterStream stored). Returns nil + false
// when no handler is registered. Used by tests that drive streams
// in-process without going through the WebSocket transport.
func (g *Gateway) LookupStream(endpoint string) (StreamHandlerFn, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	h, ok := g.streamHandlers[endpoint]
	return h, ok
}

// StreamMethods returns the canonical list of stream-mode RPC endpoint
// names registered on this gateway. Dedup by canonical slash form (same
// rationale as Methods() — handler-pointer dedup dropped second-registered
// streams with identical body closures, see Methods()'s doc). The
// contract_dump build-tag test consumes this alongside Methods() so the
// wire-diff schema sees @Remote({ mode: 'stream' }) endpoints alongside
// the unary ones.
func (g *Gateway) StreamMethods() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	seen := make(map[string]bool)
	out := make([]string, 0, len(g.streamHandlers))
	for k := range g.streamHandlers {
		slash := strings.ReplaceAll(strings.TrimPrefix(k, "/"), ".", "/")
		if seen[slash] {
			continue
		}
		seen[slash] = true
		out = append(out, slash)
	}
	sort.Strings(out)
	return out
}

// FrameEventNames returns the canonical list of downlink frame type names
// pushed to clients over /api/events.mux, /api/events.host, /api/remote.mux,
// and any other raw WS push path. The list combines the Frame* constants
// declared in events.go with the user-questions raw "question" type that
// doesn't go through the constants surface. Consumed by the contract_dump
// test alongside Methods() + cordis.EnumerateEvents().
func (g *Gateway) FrameEventNames() []string {
	return []string{
		FrameSessionEvent,
		FrameSessionSubscribed,
		FrameSessionAdded,
		FrameSessionRemoved,
		FrameApprovalAsked,
		FrameApprovalResolved,
		FrameWorkspaceChanged,
		FrameWorkspaceRemoved,
		FrameWorkspaceOrder,
		FrameArchivedChanged,
		FrameStreamError,
		"question", // user-questions pushes type:"question" raw, not via Frame* constants
	}
}

// Mount registers the /api prefix on the webserver (dsh connection host
// half).
func (g *Gateway) Mount() {
	g.ws.RegisterPrefix("/api/", g.Handler)
}

// Handler serves one /api/<method> call.
//
// Dispatches only methods registered via Register(). controller-owned
// handlers (session.*, settings.*, workspace.*, subagent.*, llm.*,
// dynamicCordisRunner.*) are populated by their controllers once those
// plugins mount (Step 5-6). Until then, this Handler answers any unknown
// method with code "unknown-command" — the same shape apiproxy returns.
func (g *Gateway) Handler(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/")

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var msg RpcMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		http.Error(w, "non-JSON body", http.StatusBadRequest)
		return
	}
	// 新版 web-dist 的 connection 模块用斜线分割 method（"session/create"），
	// 旧版 + go-harness 都用点号（"session.create"）。两边都要能解析——
	// 优先按 message envelope 的 method 字段走（信封权威），再 path 兜底。
	// Register 时已经给每个方法同时注册了点号与斜线形式，handler 这里无需再
	// 归一化——直接拿 path 的 method（path 已是协议形态）。
	effectiveMethod := msg.Method
	if effectiveMethod == "" {
		effectiveMethod = method
	}
	method = effectiveMethod
	// Validate the original bytes before legacy JSON decoding can collapse
	// duplicate fields or merge case aliases. Other RPCs retain their decoder.
	if method == "respond" || strings.ReplaceAll(method, ".", "/") == eventsResultEndpoint {
		var receipt RpcMessage
		if err := jsonv2.Unmarshal(body, &receipt, jsonv2.RejectUnknownMembers(true)); err != nil ||
			(method == "respond" && receipt.Payload != nil) || (method != "respond" && receipt.Result != nil) {
			http.Error(w, "invalid response envelope", http.StatusBadRequest)
			return
		}
		msg = receipt
	}
	// respond 端点收的是 client-response（审批/提问应答），走独立通道。
	// 响应是裸 RpcReceipt（dsh 契约）：客户端 rpcReceiptSchema 直接 parse
	// 整个响应体，四象限信封会解析失败——审批弹框的按钮点击因此失效。
	if method == "respond" {
		if msg.Type != MsgClientResponse || msg.Result == nil {
			writeReceipt(w, false, "bad-response")
			return
		}
		// Match the respond RPC ID to a pending ask waiter in the
		// dsh-aligned eventForwarder.answerByEvent map. The web-frontend's
		// legacy client-connection used to send a respond frame carrying
		// the legacy server-request envelope; the modern web-frontend
		// posts $events/result (gateway-stream.host.spec.ts:1121) so the
		// happy-path is eventForwarder.AnswerEvent. respond stays here as
		// a thin shim for any non-Typert client that still sends it
		// (e.g. older test fixtures). Both paths converge on the same
		// waiter channel.
		kind, reason := "result", ""
		if !msg.Result.OK || msg.Result.Error != nil {
			kind = "rejected"
			reason = "invalid or rejected response"
		}
		if GlobalEventForwarder().AnswerEvent(msg.RpcID, kind, msg.Result.Value, reason) {
			writeReceipt(w, true, "")
			return
		}
		writeReceipt(w, false, "not-pending")
		return
	}
	if msg.Type != MsgClientRequest {
		http.Error(w, "expected client-request", http.StatusBadRequest)
		return
	}
	// 信封方法必须与 path 一致（dsh 契约）。两边同形即可——点号 vs 斜线
	// 是同一 RPC 的不同 wire 形态，Register 时已经同时注册。
	if msg.Method != "" && msg.Method != method {
		g.reply(w, msg.RpcID, RpcResult{OK: false, Error: rpcErr(CodeBadRequest, "envelope method does not match path", map[string]any{"issues": []any{}})})
		return
	}

	if fence := g.authorized(r, method); fence != nil {
		g.reply(w, msg.RpcID, RpcResult{OK: false, Error: fence})
		return
	}

	g.mu.RLock()
	h, ok := g.methods[method]
	g.mu.RUnlock()
	if !ok {
		g.reply(w, msg.RpcID, RpcResult{OK: false, Error: InvocationUnavailable(method)})
		return
	}
	value, rpcErr := h(g.ctx, msg.Payload)
	if rpcErr != nil {
		g.reply(w, msg.RpcID, RpcResult{OK: false, Error: rpcErr})
		return
	}
	if br, ok := value.(BinaryResult); ok {
		if len(br.Attachments) == 0 {
			g.reply(w, msg.RpcID, okValue(br.Value))
			return
		}
		if err := writeBinaryReply(w, msg.RpcID, br); err != nil {
			g.reply(w, msg.RpcID, errResult(CodeInternal, err.Error()))
		}
		return
	}
	g.reply(w, msg.RpcID, okValue(value))
}

// reply writes a server-response envelope (always HTTP 200 — business
// errors ride the envelope, dsh contract).
func (g *Gateway) reply(w http.ResponseWriter, rpcID string, res RpcResult) {
	raw, _ := json.Marshal(RpcMessage{Type: MsgServerResponse, RpcID: rpcID, Result: &res})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func init() { loader.Register("typert-gateway", Plugin()) }

// Plugin provides the typertGateway service, mounts the /api prefix, the
// two legacy WS downlinks (events.mux / events.host), and the
// /api/remote.mux stub (Step 4 replaces the stub with the full stream mux).
//
// Step 3: NO controllers are registered here. cordis.yml still points at
// apiproxy for the active serve mode; typert-gateway's Plugin is reachable
// from tests and from the swap in Step 7.
//
// host.describe is registered here (rather than in a controller) because
// it is a transport-level handshake method used by the gateway itself
// before any controller is available — analogous to how apiproxy
// registers it directly.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "typert-gateway",
		Inject: []string{"webServer"},
		Apply: func(ctx *cordis.Context, _ any) error {
			ws, ok := cordis.GetAs[*httpserver.Server](ctx, "webServer")
			if !ok {
				return fmt.Errorf("typert-gateway: webServer service missing")
			}

			g := New(ctx, ws)

			// (legacy /api/events.mux + /api/events.host SSE/WS endpoints
			// were removed in commit 4 — the dsh repo has no equivalent
			// and grep confirms go-harness web-frontend never consumes
			// them. The new typed stream endpoints ride /api/remote.mux.)

			// /api/remote.mux is the Typert stream mux path. Step 4 wires
			// it to gatewayServeWS (in stream.go) which handles $events
			// fully and returns remote-not-found for unported endpoints
			// (session/control / session/follow / workspace/follow —
			// Step 5-6 controllers fill these in).
			ws.RegisterUpgrade("/api/remote.mux", gatewayServeWS)

			// host.describe is the transport-level handshake method.
			g.Register("host.describe", func(_ *cordis.Context, _ json.RawMessage) (any, *RpcError) {
				cwd, _ := os.Getwd()
				return map[string]any{
					"version":          "0.1.0",
					"cwd":              cwd,
					"provider":         "deepseek-official",
					"model":            "deepseek-flash",
					"attachedSessions": 0,
					"canOpenPath":      false,
					// Memory snapshot (runtime.MemStats) — cheap, zero-IO.
					// dsh wire shape doesn't define these, so the field is
					// additive and ignored by older clients.
					"memory": runtimeMemSnapshot(),
				}, nil
			})

			// host.runtimeStats returns the structured runtime footprint
			// (live session/agent counts, cold-cache size, projection
			// known-set size, storage-domain record counts, plus
			// runtime.MemStats). Each optional source is looked up
			// independently — missing services just zero out that field
			// rather than failing the whole call, so the endpoint stays
			// useful while plugins are still mounting (boot race).
			//
			// Wire shape is go-harness-local; not part of dsh.
			g.Register("host.runtimeStats", func(ctx *cordis.Context, _ json.RawMessage) (any, *RpcError) {
				out := map[string]any{
					"memory":               runtimeMemSnapshot(),
					"liveSessions":         0,
					"liveAgents":           0,
					"projectionKnown":      0,
					"coldCacheEntries":     0,
					"projCacheRecords":     0,
					"hubClients":           0,
					"hostFrameSubscribers": 0,
					// Breakdown: per-component byte estimate + count.
					// Sum of breakdown bytesMB ≈ memory.heapAllocMB (minus
					// runtime/cordis framework overhead). The "est" suffix
					// signals these are coarse estimates — see the
					// const-block in each component for the per-unit figure.
					"breakdown": map[string]any{
						"sessions":        map[string]any{"count": 0, "bytesMB": int64(0), "est": "N events × 1500 B + N ids × 60 B"},
						"agents":          map[string]any{"count": 0, "bytesMB": int64(0), "est": "N agents × 50 KB"},
						"projectionCache": map[string]any{"count": 0, "bytesMB": int64(0), "est": "Σ sess.Bytes() for known + rows × 300 B"},
						"persistence":     map[string]any{"count": 0, "bytesMB": int64(0), "est": "cold LRU Σ session.Bytes()"},
						"storageDomain":   map[string]any{"count": 0, "bytesMB": int64(0), "est": "Σ records × 200 B"},
						"hubs":            map[string]any{"count": 0, "bytesMB": int64(0), "est": "N clients × 8 KB"},
					},
					"topSessions": []session.SessionFootprint{},
				}
				if v, ok := ctx.Get("sessions"); ok {
					if st, ok := v.(*session.Store); ok {
						live := st.List()
						out["liveSessions"] = len(live)
						out["breakdown"].(map[string]any)["sessions"] = map[string]any{
							"count":   len(live),
							"bytesMB": st.Bytes() / (1024 * 1024),
							"est":     "N events × 1500 B + N ids × 60 B",
						}
						out["topSessions"] = st.TopSessions(10)
					}
				}
				if v, ok := ctx.Get("agents"); ok {
					if reg, ok := v.(*agent.AgentRegistry); ok {
						out["liveAgents"] = len(reg.List())
						out["breakdown"].(map[string]any)["agents"] = map[string]any{
							"count":   len(reg.List()),
							"bytesMB": reg.Bytes() / (1024 * 1024),
							"est":     "N agents × 50 KB",
						}
					}
				}
				if v, ok := ctx.Get("sessionProjectionCache"); ok {
					if svc, ok := v.(*projcache.Service); ok {
						out["projectionKnown"] = svc.KnownSize()
						out["projCacheRecords"] = svc.TableRecordCount()
						out["breakdown"].(map[string]any)["projectionCache"] = map[string]any{
							"count":   svc.TableRecordCount(),
							"bytesMB": svc.Bytes() / (1024 * 1024),
							"est":     "Σ sess.Bytes() for known + rows × 300 B",
						}
					}
				}
				if v, ok := ctx.Get("sessionPersistence"); ok {
					if st, ok := v.(*sessionpersistence.Store); ok {
						out["coldCacheEntries"] = st.ColdSize()
						out["breakdown"].(map[string]any)["persistence"] = map[string]any{
							"count":   st.ColdSize(),
							"bytesMB": st.Bytes() / (1024 * 1024),
							"est":     "cold LRU Σ session.Bytes()",
						}
					}
				}
				if v, ok := ctx.Get("storageDomain"); ok {
					if fac, ok := v.(*storagedomain.Facility); ok {
						// Sum across every open domain's tables — the
						// storage-domain layer may open multiple domains
						// (session_projcache, settings, ...).
						var totalBytes int64
						var totalRecords int
						if d, err := fac.Open(projcache.Spec()); err == nil {
							for _, t := range d.TableNames() {
								c := d.RecordCount(t)
								totalRecords += c
								totalBytes += d.Bytes(t)
							}
						}
						out["breakdown"].(map[string]any)["storageDomain"] = map[string]any{
							"count":   totalRecords,
							"bytesMB": totalBytes / (1024 * 1024),
							"est":     "Σ records × 200 B",
						}
					}
				}
				// hostFrameSubs is a package-level global (single gateway
				// instance per process), so a direct read is sufficient.
				out["hostFrameSubscribers"] = hostFrameSubCount()
				return out, nil
			})

			// host.bootProfile returns the boot-time memory profiler
			// snapshot (per-plugin Apply heap delta + duration, sorted
			// both by mount order and by cost). go-harness-local; not
			// part of dsh. Read-only; recorder keeps accumulating during
			// runtime if Reconcile re-mounts entries.
			g.Register("host.bootProfile", func(_ *cordis.Context, _ json.RawMessage) (any, *RpcError) {
				rec := loader.GetRecorder()
				if rec == nil {
					return map[string]any{
						"finished": false,
						"byOrder":  []any{},
						"byCost":   []any{},
						"total":    map[string]any{"name": "TOTAL", "deltaHeapAlloc": 0, "deltaHeapInuse": 0, "deltaHeapObjects": 0, "durationMs": 0},
					}, nil
				}
				return rec.Snapshot(), nil
			})

			g.Mount()
			currentGatewayPtr.Store(g)

			if _, err := ctx.Provide("typertGateway", g, nil); err != nil {
				return err
			}
			stopLlmBridge := startLlmEventBridges(ctx)
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					_ = stopLlmBridge()
					return nil
				}, nil
			})
		},
	}
}

// handleEventsResult routes a browser-side waterfall result to the
// matching PublishAsk waiter (the eventForwarder's askWaiters map).
// Both clientId and eventId are tried as match keys to absorb the
// dsh typert-bridge's occasional name shadowing (some implementations
// use eventId; dsh typert-bridge uses clientId).
//
// Wire shape (dsh api-gateway stream-protocol.ts + test fixture
// sendEventResult): the browser POSTs a standard client-request
// envelope {type, rpcId, method:"$events/result", payload:{args:
// <RemoteEventResult>}} — args is nested inside payload, NOT at
// top level. DecodeEnvelope's three shapes don't cover this layout,
// so we read it directly.
func (g *Gateway) handleEventsResult(_ *cordis.Context, payload json.RawMessage) (any, *RpcError) {
	var env struct {
		Args struct {
			ClientID string          `json:"clientId"`
			EventID  json.RawMessage `json:"eventId"`
			Outcome  struct {
				Kind  string          `json:"kind"`
				Value json.RawMessage `json:"value,omitempty"`
				Error *struct {
					Name    string          `json:"name"`
					Message string          `json:"message"`
					Code    string          `json:"code,omitempty"`
					Details json.RawMessage `json:"details,omitempty"`
				} `json:"error,omitempty"`
			} `json:"outcome"`
		} `json:"args"`
	}
	if err := jsonv2.Unmarshal(payload, &env, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, RpcErr(CodeBadRequest, err.Error(), nil)
	}
	if env.Args.Outcome.Kind == "" {
		return nil, RpcErr(CodeBadRequest, "$events/result: outcome.kind required", nil)
	}
	outcome := "result"
	errMsg := ""
	switch env.Args.Outcome.Kind {
	case "result":
		if env.Args.Outcome.Error != nil {
			return nil, RpcErr(CodeBadRequest, "$events/result: result with error", nil)
		}
	case "next":
		// "next" means "delegate to the next listener" in a
		// multi-listener waterfall. The user-questions waterfall has
		// exactly one listener (the controller), so "next" without
		// a chain means the answerer is bailing out — treat as
		// a reject with the standard dismissal message so the
		// pending settles with ErrCodeAskCancelled
		outcome = "rejected"
		errMsg = "the answerer returned next with no further listener"
	case "rejected":
		outcome = "rejected"
		if env.Args.Outcome.Error != nil {
			errMsg = env.Args.Outcome.Error.Message
		}
	default:
		return nil, RpcErr(CodeBadRequest,
			"$events/result: unknown outcome.kind "+env.Args.Outcome.Kind, nil)
	}
	value := env.Args.Outcome.Value
	if value == nil {
		value = json.RawMessage("null")
	}
	// clientId is a legacy alias only when eventId is absent.
	id := env.Args.ClientID
	if env.Args.EventID != nil {
		var explicit string
		if err := json.Unmarshal(env.Args.EventID, &explicit); err != nil || explicit == "" {
			return nil, RpcErr(CodeBadRequest, "$events/result: invalid eventId", nil)
		}
		id = explicit
	}
	if !globalEventForwarder.AnswerEvent(id, outcome, value, errMsg) {
		// dsh api-gateway host-spec: return ok:false (gateway/internal)
		// when no matching active event stream exists. We surface the
		// same shape for parity.
		return nil, &RpcError{
			Code:    CodeInternal,
			Message: "$events/result: identifies no active event stream (eventId=" + id + ", clientId=" + env.Args.ClientID + ")",
		}
	}
	return map[string]any{"ok": true}, nil
}

// runtimeMemSnapshot returns the relevant runtime.MemStats fields as a
// JSON-friendly map. Exposed via host.describe (top-level handshake) and
// host.runtimeStats (structured runtime stats); kept as a free function
// so both call sites stay aligned.
func runtimeMemSnapshot() map[string]any {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return map[string]any{
		"heapAllocMB":  ms.HeapAlloc / (1024 * 1024),
		"heapSysMB":    ms.HeapSys / (1024 * 1024),
		"heapInuseMB":  ms.HeapInuse / (1024 * 1024),
		"heapObjects":  ms.HeapObjects,
		"sysMB":        ms.Sys / (1024 * 1024),
		"numGoroutine": runtime.NumGoroutine(),
		"numGC":        ms.NumGC,
		"nextGCMB":     ms.NextGC / (1024 * 1024),
	}
}

// hostFrameSubCount returns the number of active hostFrameSubscribers
// (the package-level map declared in events.go; read under the same
// hostFrameMu lock used by hostFrameSubscribe/Unsub for consistency).
func hostFrameSubCount() int {
	hostFrameMu.Lock()
	defer hostFrameMu.Unlock()
	return len(hostFrameSubs)
}

// remoteMuxStub is retained as a build-time anchor for the prior Step 3
// stub-mode path; the active /api/remote.mux handler is now gatewayServeWS
