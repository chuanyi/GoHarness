package sessioncontroller

// session/control + session/follow stream-mode Remote handlers.
// Was in host/apiproxy/gateway_hub.go (serveSessionControl /
// serveSessionFollow) — relocated here as part of session-controller.
//
// Both streams live on the typert-gateway's /api/remote.mux. handleOpen
// (in typert-gateway/stream.go) consults the gateway's streamHandlers
// registry; this controller registers session/control + session/follow
// during Apply().

import (
	"encoding/json"
	"log/slog"
	"time"

	"go-harness/core/session"
	gateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// sessionFollowReq mirrors dsh SessionFollowRequest (packages/api/
// session-controller/src/types.ts:204). Used both for in-handler JSON
// unpacking AND for the contract-dump parameter introspection (Phase B.2
// wire-diff `missing-on-go=address,maxMessages,assistantStream`).
//
// Only the top-level keys are reported in the contract; the address
// sub-shape is encoded by the dsh schema as a union of literal kinds.
type sessionFollowReq struct {
	Address struct {
		Kind            string `json:"kind"`
		ID              string `json:"id"`
		SessionID       string `json:"sessionId"`
		ParentSessionID string `json:"parentSessionId"`
		ChildSessionID  string `json:"childSessionId"`
		Mode            string `json:"mode,omitempty"`
	} `json:"address"`
	MaxMessages     int         `json:"maxMessages,omitempty"`
	AssistantStream bool        `json:"assistantStream,omitempty"`
	TurnWindow      *turnWindow `json:"turnWindow,omitempty"`
}

// registerStreams installs session/control + session/follow on the
// typert-gateway stream handler registry.
func (sc *Controller) registerStreams() {
	sc.gateway.RegisterStream("session/control", sc.serveSessionControl)
	gateway.RegisterTypedStream[sessionFollowReq](sc.gateway, "session/follow", sc.serveSessionFollow)
}

// serveSessionControl pushes the baseline (projections per session) and
// then forwards every projection frame as an item (dsh 0.1.7
// SessionControlBaseline = {projections}; the control stream carries only
// baseline + projection frames).
//
// Projection baseline goes through `projectionValues(sess)` — the same
// helper session.history uses — so every client-visible fold unit
// (title / todos / tokenUsage / contextBreakdown /
// subagentModelSelectionPolicy / **modelSelection**) lands in the
// baseline. The browser's faceOf('modelSelection') reads this seed;
// without it the front-end ModelDirectory.syncInputs treats the
// catalog as still loading — see docs/diagnostics/2026-09-model-loading.md.
//
// dsh 0.1.7 moved jobs out of this stream to the `job` namespace
// (host/typert/controllers/job-controller): the browser's
// SessionManager.handleControlFrame treats every non-baseline frame as a
// projection and decodes its seq with the strict SessionSeq, so a `jobs`
// frame here would fail the whole control stream.
func (sc *Controller) serveSessionControl(payload json.RawMessage, abort <-chan struct{}, write func(any) error) {
	projections := map[string]interface{}{}
	for _, sess := range sc.sessions.List() {
		projections[sess.ID()] = map[string]interface{}{
			"asOfSeq": int64(-1),
			"values":  sc.projectionValues(sess),
		}
	}
	baseline := map[string]interface{}{
		"type": "baseline",
		"value": map[string]interface{}{
			"projections": projections,
		},
	}
	_ = write(baseline)

	ch, unsub := hostFrameSubscribe()
	defer unsub()
	for {
		select {
		case raw, ok := <-ch:
			if !ok {
				return
			}
			var frame map[string]interface{}
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			switch frame["type"] {
			case "projection":
				// dsh parity (packages/api/session-controller/src/control.ts):
				// wire frame type is the bare 'projection'. Nothing else
				// (assistant-stream, jobs) rides session/control: the
				// browser decodes every non-baseline frame as a projection
				// and a foreign frame kills the stream. assistant-stream
				// belongs on session/follow; jobs on job/list.
				_ = write(frame)
			}
		case <-abort:
			return
		}
	}
}

// hostFrameSubscribe is the helper that subscribes to typed host-frame
// broadcasts (gateway.PublishHostFrame). The dsh-aligned entry point
// for session/follow + session/control + workspace/follow streams.
// Pkg-level so tests can override.
var hostFrameSubscribe = func() (<-chan json.RawMessage, func()) {
	return gateway.HostFrameSubscribe()
}

// serveSessionFollow pushes a snapshot frame then forwards session/event
// broadcasts as event items. Only events for this sessionId are forwarded.
// Implements dsh history.follow (stream-mode Remote).
//
// Address shapes (dsh SessionAddress union, types.ts):
//   - { kind: 'session', sessionId }                       → ordinary session
//   - { kind: 'session', id }                              → older wire
//   - { kind: 'subagent', parentSessionId, childSessionId, mode }
//     → direct-subagent address (catalog-discovered, no Agent created)
//     — childSessionId is the durable child Session id; the browser
//     never re-keys it through sessionId or id.
func (sc *Controller) serveSessionFollow(payload json.RawMessage, abort <-chan struct{}, write func(any) error) {
	var sessionID string
	var addr sessionAddress
	var maxMessages int
	var tw *turnWindow
	if len(payload) > 0 {
		// wire shape variants: try most-specific first.
		var s1 struct {
			Args struct {
				Request struct {
					Address     sessionAddress `json:"address"`
					MaxMessages int            `json:"maxMessages"`
					TurnWindow  *turnWindow    `json:"turnWindow"`
				} `json:"request"`
			} `json:"args"`
		}
		_ = json.Unmarshal(payload, &s1)
		addr = s1.Args.Request.Address
		sessionID = pickAddressID(addr)
		maxMessages = s1.Args.Request.MaxMessages
		tw = s1.Args.Request.TurnWindow
		if sessionID == "" {
			var s2 struct {
				Args struct {
					Address     sessionAddress `json:"address"`
					MaxMessages int            `json:"maxMessages"`
					TurnWindow  *turnWindow    `json:"turnWindow"`
				} `json:"args"`
			}
			_ = json.Unmarshal(payload, &s2)
			addr = s2.Args.Address
			sessionID = pickAddressID(addr)
			maxMessages = s2.Args.MaxMessages
			tw = s2.Args.TurnWindow
		}
		if sessionID == "" {
			var s3 struct {
				Address     sessionAddress `json:"address"`
				MaxMessages int            `json:"maxMessages"`
				TurnWindow  *turnWindow    `json:"turnWindow"`
			}
			_ = json.Unmarshal(payload, &s3)
			addr = s3.Address
			sessionID = pickAddressID(addr)
			maxMessages = s3.MaxMessages
			tw = s3.TurnWindow
		}
	}
	if sessionID == "" {
		_ = write(remoteError("session/not-found", "api-gateway: session/follow requires address.id"))
		return
	}
	if maxMessages <= 0 {
		maxMessages = 200
	}
	if msg := validateTurnWindow(maxMessages, tw); msg != "" {
		_ = write(remoteError(gateway.CodeBadRequest, msg))
		return
	}
	started := time.Now()
	var loadTime, historyTime, projectionTime time.Duration
	result := "resolving session"
	sentSnapshot := false
	reportOpen := func() {
		if sc.followLogger == nil {
			return
		}
		elapsed := time.Since(started)
		level := slog.LevelDebug
		if elapsed >= time.Second || !sentSnapshot {
			level = slog.LevelWarn
		}
		sc.followLogger.Log(sc.ctx.Std(), level, "session/follow opening",
			"session", sessionID, "result", result, "elapsed", elapsed,
			"load", loadTime, "history", historyTime, "projections", projectionTime)
	}
	defer func() {
		if !sentSnapshot {
			reportOpen()
		}
	}()
	sess, ok := sc.sessions.Get(sessionID)
	if !ok && sc.index != nil {
		if loaded, err := sc.index.materialize(sessionID); err == nil {
			sess = loaded
			ok = true
		}
	}
	loadTime = time.Since(started)
	if !ok {
		ae := addressNotFound(addr, sessionID)
		result = ae.Code
		_ = write(remoteError(ae.Code, ae.Message))
		return
	}
	if ae := validateAddress(addr, sess); ae != nil {
		result = ae.Code
		_ = write(remoteError(ae.Code, ae.Message))
		return
	}
	select {
	case <-abort:
		result = "canceled before history"
		return
	default:
	}
	historyStarted := time.Now()
	// Subscribe before reading the snapshot: an event appended in between
	// is then either in the snapshot (and skipped by nextSeq) or arrives
	// as a frame — never lost.
	ch, unsub := hostFrameSubscribe()
	defer unsub()
	events := sess.Events()
	cursor := int64(-1)
	if n := len(events); n > 0 {
		cursor = events[n-1].Seq
	}
	// maxMessages counts MESSAGES, not events (dsh paginate). Windowing by
	// raw event count clipped the user's prompt out of every restored
	// session — see history_page.go for the full bug note.
	window, hasMore := paginateByMessages(events, -1, maxMessages, cursor, tw)
	records := make([]map[string]any, 0, len(window))
	for _, ev := range window {
		records = append(records, map[string]any{
			"type":  "event",
			"event": normalizeHistoryEvent(ev),
		})
	}
	historyTime = time.Since(historyStarted)
	select {
	case <-abort:
		result = "canceled before projections"
		return
	default:
	}
	projectionStarted := time.Now()
	// Same projection baseline as session.control + session.history —
	// every client-visible fold unit lands in `values`. Without
	// modelSelection the follow seed also leaves the front-end
	// pinned at "正在刷新模型列表…" for the same reason the control
	// baseline did.
	projValues := sc.projectionValues(sess)
	projectionTime = time.Since(projectionStarted)
	select {
	case <-abort:
		result = "canceled before snapshot"
		return
	default:
	}
	// assistantStream is the dsh session/follow opening baseline for the
	// opted-in Assistant stream (dsh @Remote('follow') sends
	// assistantStream: true unconditionally; SessionJournalStreamTransport
	// throws 'gateway/internal: session assistant stream omitted its
	// opted-in opening baseline' if the snapshot lacks this field —
	// packages/api/session-controller/src/client/transport.ts:186).
	// Empty baseline is { revision: 0 }; revisions advance through
	// assistant-stream frames emitted by the Agent loop. go-harness does
	// not yet publish live assistant-stream frames, so the revision stays
	// at 0 across reconnects — the browser's reconnect plan tolerates a
	// matching baseline and re-arms on the next chunk frame. See
	// docs/diagnostics/2026-09-session-follow-opening-baseline.md.
	snapshot := map[string]any{
		// Seed the inherited route before either UI enables the first send.
		"defaultModel": sc.defaultModel.SessionDefault(),
		"type":         "snapshot",
		"header":       serializeSessionHeader(sess.Header()),
		"cursor":       cursor,
		"records":      records,
		"hasMore":      hasMore,
		"projections": map[string]any{
			"asOfSeq": cursor,
			"values":  projValues,
		},
		"assistantStream": map[string]any{
			"revision": 0,
		},
	}
	if err := write(snapshot); err != nil {
		result = "snapshot write failed"
		return
	}
	sentSnapshot, result = true, "snapshot sent"
	reportOpen()
	// dsh history promote: opening an ordinary Session starts its Agent in
	// the background after snapshot delivery, so a reopened parent becomes
	// available to its continuable children. Subagent children are
	// activated only through their parent (never with a plain agent); a
	// fork carries parentSession but is an ordinary Session.
	if h := sess.Header(); h.Origin != subagentOrigin && sc.agents != nil {
		if _, live := sc.agents.Get(sessionID); !live {
			go func() {
				if _, err := sc.ResolveAgent(sessionID); err != nil {
					sc.ctx.Logger().Warn("session/follow: background activation failed", "session", sessionID, "error", err.Error())
				}
			}()
		}
	}

	nextSeq := cursor + 1
	for {
		select {
		case raw, ok := <-ch:
			if !ok {
				return
			}
			var frame map[string]any
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			// dsh session-controller README §"Web adapter explicitly opts
			// into cursorless Assistant frames" — the follow stream's
			// SessionFollowFrame union accepts three top-level kinds:
			// 'snapshot' | 'event' | 'assistant-stream'. Projection /
			// jobs frames belong on the session/control stream and would
			// crash RemoteJournalStream.acceptEntry here (it routes
			// every entry through SessionHistoryRecord which lacks a
			// `.event` payload for projection types), so we still drop
			// those. assistant-stream frames carry `{type, frame}` with
			// no sessionId/seq — forward them verbatim so the browser's
			// ClientAssistantStream.acceptFrame folds them into transient
			// rows the ui-chat Conversation assembler renders as live
			// chunks. Without the assistant-stream case the assistant
			// turn only renders on the final assistant/message arrival
			// ("all at once").
			switch frame["type"] {
			case "event":
				if frame["sessionId"] != sessionID {
					continue
				}
				f, _ := frame["seq"].(float64)
				seq := int64(f)
				if seq < nextSeq {
					continue
				}
				// Broadcasts can arrive out of seq order (concurrent
				// appenders emit after releasing the log lock) or be
				// dropped for a slow consumer. The log already holds
				// every event up to seq, so deliver the gap from it in
				// order instead of skipping it for good — the follower
				// never sees a hole (regression: a steered agent-message
				// vanished from the TUI when its broadcast lost the race).
				if seq > nextSeq {
					logged := sess.Events()
					for gap := nextSeq; gap < seq && gap < int64(len(logged)); gap++ {
						if logged[gap].Seq == gap {
							_ = write(followEventFrame(sessionID, logged[gap]))
						}
					}
				}
				nextSeq = seq + 1
				_ = write(frame)
			case "assistant-stream":
				// The host broadcast carries every session's live frames:
				// forward only this session's (a child's follow otherwise
				// rendered its parent's streaming text). The routing key
				// is host-only — the wire frame stays dsh {type, frame}.
				// Buffered frames at or before the snapshot cursor are
				// suppressed by ClientAssistantStream.replace() on the FE
				// side (assistant-stream.ts:69-94).
				if frame["sessionId"] != sessionID {
					continue
				}
				delete(frame, "sessionId")
				_ = write(frame)
			default:
				// projection / jobs / unknown — drop (see comment above).
			}
		case <-abort:
			return
		}
	}
}

// followEventFrame is the session/follow `event` frame for one log event —
// the same shape the session/event bridge broadcasts.
func followEventFrame(sessionID string, ev session.Event) map[string]any {
	return map[string]any{
		"type":      "event",
		"sessionId": sessionID,
		"seq":       ev.Seq,
		"event":     serializeEventForFollow(ev),
	}
}

// serializeEventForFollow keeps wire fields verbatim (seq/time/type/data +
// surfaceOp + sourceEventSeqs). Data is already lossless-JSON.
//
// user/message and assistant/message payloads re-decode the inner
// `message` value as llm.Message so the typed MarshalJSON (which emits
// the dsh nested image-block shape) runs. Without this re-decode, the
// stored ev.Data is a generic map[string]any (losslessjson round-trip
// drops Go type info) and a default-map marshal would re-emit the flat
// image shape — the dsh browser's ui-attachment slot would then read
// block.attachment as undefined and fall back to "附加内容块".
func serializeEventForFollow(ev session.Event) map[string]any {
	out := map[string]any{
		"seq":  ev.Seq,
		"time": ev.Time,
		"type": ev.Type,
	}
	if ev.Data != nil {
		raw, err := serializeEventDataForWire(ev)
		if err == nil && len(raw) > 0 && string(raw) != "null" {
			out["data"] = json.RawMessage(raw)
		}
	}
	if (ev.SurfaceOp != session.SurfaceOp{}) {
		out["surfaceOp"] = ev.SurfaceOp
	}
	if len(ev.SourceEventSeqs) > 0 {
		out["sourceEventSeqs"] = ev.SourceEventSeqs
	}
	return out
}

// serializeEventDataForWire marshals ev.Data to wire bytes, preferring
// a typed round-trip for events that carry an llm.Message payload so
// the dsh ContentBlock shape (nested image attachment) is preserved.
// Other event types fall back to a plain losslessjson marshal of the
// stored generic map.
func serializeEventDataForWire(ev session.Event) ([]byte, error) {
	switch ev.Type {
	case "user/message", "assistant/message":
		return marshalMessageEventData(ev.Data)
	default:
		return losslessjson.Marshal(ev.Data)
	}
}

// marshalMessageEventData decodes the message-shaped event data into
// an llm.Message, then re-encodes via Go's json.Marshal so
// ContentBlock.MarshalJSON fires (the dsh nested image-block shape).
//
// The stored data is the llm.Message itself (NOT wrapped in a
// "message" key — session.Append receives the Message directly and
// losslessjson round-trips the fields at the top level). Other event
// types carry payloads at this level too (e.g. turn/start has
// {"turn": N}), so a fall-through to the generic map keeps any
// unknown fields preserved.
func marshalMessageEventData(data losslessjson.Value) ([]byte, error) {
	raw, err := losslessjson.Marshal(data)
	if err != nil {
		return nil, err
	}
	// Probe: only treat the payload as a Message when the "role" key
	// is present (user/message, assistant/message both carry role).
	// Otherwise fall through to the generic map.
	var probe struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.Role == "" {
		return raw, nil
	}
	var msg llm.Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		// Decode failed — fall back to the generic map so we don't
		// drop the event on the floor.
		return raw, nil
	}
	return json.Marshal(msg)
}

// serializeSessionHeader renders a session.Header into the dsh wire shape.
func serializeSessionHeader(h session.Header) map[string]any {
	out := map[string]any{
		"version":   h.Version,
		"id":        h.ID,
		"createdAt": h.CreatedAt,
	}
	if h.Cwd != "" {
		out["cwd"] = h.Cwd
	}
	if h.ParentSession != "" {
		out["parentSession"] = h.ParentSession
	}
	if h.Origin != "" {
		out["origin"] = h.Origin
	}
	if h.DelegationDepth != 0 {
		out["delegationDepth"] = h.DelegationDepth
	}
	if h.SeedLength != 0 {
		out["seedLength"] = h.SeedLength
	}
	return out
}

// remoteError wraps a wire error frame in the item stream channel.
// Typert stream protocol: errors ride inside item frames OR a separate
// error frame; for follow/control we use the item shape so the client
// can match a single tag.
func remoteError(code, msg string) map[string]any {
	return map[string]any{
		"type":    "error",
		"code":    code,
		"message": msg,
	}
}

// pickAddressID resolves the durable session id carried by one wire address.
// Ordinary session addresses use sessionId (older wire used id); a
// direct-subagent address uses childSessionId — a child Session is its own
// durable log, and the wire deliberately avoids re-keying it under
// sessionId so the catalog and the history stream stay in lock-step on the
// same identity.
func pickAddressID(addr sessionAddress) string {
	if addr.ChildSessionID != "" {
		return addr.ChildSessionID
	}
	if addr.SessionID != "" {
		return addr.SessionID
	}
	return addr.ID
}
