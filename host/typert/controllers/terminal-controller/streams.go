package terminalcontroller

import (
	"encoding/json"
	"time"
)

// ── Stream: terminal/follow ──────────────────────────────────────────

// serveFollow emits the current screen snapshot, then ordered output
// frames, then state frames as the terminal's lifecycle progresses.
//
// dsh flow (terminal-controller/src/index.ts:215-219 → terminal.ts):
//
//	snapshot frame: { type:"snapshot", sequence, screen, info }
//	output   frame: { type:"output",   sequence, data }
//	state    frame: { type:"state",    info }
//
// We pump the underlying subprocess.TerminalHandle.Output() reader
// line-by-line, accumulating bytes per frame and emitting one frame
// per pump cycle. Each subscriber gets its own tee off the shared
// scrollback buffer (the source of truth).
func (c *Controller) serveFollow(payload json.RawMessage, abort <-chan struct{}, write func(any) error) {
	req := decodeFollowPayload(payload)
	if req.AgentID == "" {
		_ = write(errorFrame("gateway/bad-request", "agentId is required"))
		return
	}
	if req.ID == "" {
		_ = write(errorFrame("gateway/bad-request", "id is required"))
		return
	}
	if req.AttachmentID == "" {
		_ = write(errorFrame("gateway/bad-request", "attachmentId is required"))
		return
	}
	o := c.owner(req.AgentID)
	c.mu.Lock()
	bt, ok := o.terminals[req.ID]
	c.mu.Unlock()
	if !ok {
		_ = write(errorFrame("terminal/unavailable", "Terminal no longer exists in this Session"))
		return
	}

	bt.subsMu.Lock()
	bt.subscribers++
	bt.subsMu.Unlock()
	defer func() {
		bt.subsMu.Lock()
		bt.subscribers--
		bt.subsMu.Unlock()
		bt.releaseController(req.AttachmentID)
	}()

	// Attach with exclusive input control; an older attachment becomes
	// read-only (dsh terminal.ts:71-102 BrowserTerminal.follow — every
	// new follow attachment unconditionally steals the controller slot,
	// no "only if free" check). Must happen BEFORE the snapshot below so
	// this attachment's own first frame already reflects it as writable;
	// the stateTicker poll further down demotes any older attachment
	// once it notices controllerId no longer matches its own.
	bt.takeController(req.AttachmentID)

	// Snapshot: scrollback is the raw bytes the PTY has emitted so
	// far. The client (xterm headless) interprets them on receipt.
	// Subscribe in the same critical section as the snapshot. Any chunk
	// after snapSeq is queued while the snapshot frame is being written.
	bt.scrollbackMu.Lock()
	screen := append([]byte(nil), bt.scrollback...)
	snapSeq := bt.snapshotSequence()
	sub, cleanup := c.subscribeOutput(bt)
	bt.scrollbackMu.Unlock()
	defer cleanup()
	info := bt.snapshot()
	lastControllerID := info.ControllerID
	if err := write(TerminalFrame{
		Type:     "snapshot",
		Sequence: snapSeq,
		Screen:   string(screen),
		Info:     &info,
	}); err != nil {
		return
	}

	stateTicker := time.NewTicker(200 * time.Millisecond)
	defer stateTicker.Stop()

	for {
		select {
		case <-abort:
			return
		case <-o.lifetime.Done():
			info := bt.snapshot()
			_ = write(TerminalFrame{Type: "state", Info: &info})
			return
		case chunk, open := <-sub:
			if !open {
				info := bt.snapshot()
				_ = write(TerminalFrame{Type: "state", Info: &info})
				return
			}
			if err := write(TerminalFrame{
				Type:     "output",
				Sequence: chunk.seq, // assigned ONCE by pumpOutput, shared by all subscribers
				Data:     string(chunk.data),
			}); err != nil {
				return
			}
		case <-stateTicker.C:
			// Poll for a controller change: another follow attachment
			// (e.g. a second browser tab, or this same view reconnecting
			// via "接管输入"/take control) may have stolen the slot since
			// our last frame. dsh pushes this synchronously via its
			// followers Set broadcast (terminal.ts:84,99); the Go pump
			// only fans out output chunks over a channel, so a poll is
			// the lowest-risk way to reach the same effect without a
			// second broadcast plumbing path. Only push when it actually
			// changed — matches every other frame here (no polling noise
			// on an unchanged terminal).
			if info := bt.snapshot(); !controllerIDEqual(info.ControllerID, lastControllerID) {
				lastControllerID = info.ControllerID
				if err := write(TerminalFrame{Type: "state", Info: &info}); err != nil {
					return
				}
			}
		}
	}
}

// subscribeOutput adds ch to bt's broadcast list. The central
// pumpOutput goroutine owns the only legal reader of bt.handle.Output();
// every byte it consumes is appended to scrollback AND fanned out to
// every registered subscriber channel. Subscribers can join at any
// point and immediately receive the accumulated scrollback as their
// snapshot.
//
// The previous design had pumpOutput and per-subscriber goroutines
// all calling Read on the same handle.Output() io.Reader — only one
// of them would win per chunk, leaving the others racing for EOF.
// This central-pump pattern matches the dsh BrowserTerminal
// (terminal.ts) lifecycle: one reader, many viewers.
func (c *Controller) subscribeOutput(bt *browserTerminal) (chan frameChunk, func()) {
	ch := make(chan frameChunk, 32)
	bt.subMu.Lock()
	if bt.outputDone {
		close(ch)
	} else {
		bt.subs = append(bt.subs, ch)
	}
	bt.subMu.Unlock()
	cleanup := func() {
		bt.subMu.Lock()
		defer bt.subMu.Unlock()
		for i, s := range bt.subs {
			if s == ch {
				bt.subs = append(bt.subs[:i], bt.subs[i+1:]...)
				break
			}
		}
	}
	return ch, cleanup
}

// ── Stream: terminal/retain ──────────────────────────────────────────

// serveRetain acknowledges a read-only window hold. We emit one
// {type:"retained"} frame and block on abort (dsh terminal-controller
// src/index.ts:197-205). When the browser cancels the stream the
// caller tears down its UI tab; we simply unblock and return.
func (c *Controller) serveRetain(payload json.RawMessage, abort <-chan struct{}, write func(any) error) {
	req := decodeRetainPayload(payload)
	if req.SessionID == "" {
		_ = write(errorFrame("gateway/bad-request", "sessionId is required"))
		return
	}
	if req.ID == "" {
		_ = write(errorFrame("gateway/bad-request", "id is required"))
		return
	}
	o := c.owner(req.SessionID)
	c.mu.Lock()
	_, closed := o.closed[req.ID]
	_, exists := o.terminals[req.ID]
	c.mu.Unlock()
	if closed {
		_ = write(errorFrame("terminal/unavailable", "Terminal was closed in this Session"))
		return
	}
	if !exists {
		_ = write(errorFrame("terminal/unavailable", "Terminal no longer exists in this Session"))
		return
	}
	if err := write(TerminalRetentionFrame{Type: "retained"}); err != nil {
		return
	}
	<-abort
}

// ── helpers ───────────────────────────────────────────────────────────

func errorFrame(code, message string) map[string]any {
	return map[string]any{
		"type":  "error",
		"error": map[string]any{"code": code, "message": message},
	}
}

// decodeFollowPayload parses the wire payload into our typed shape,
// tolerating the three envelope forms DecodeEnvelope supports
// (top-level / {args:{...}} / {args:{request:{...}}}) — the gateway
// already flattened for unary, but the stream-side payload keeps the
// outer wrapping some clients send.
func decodeFollowPayload(payload json.RawMessage) terminalFollowReq {
	var req terminalFollowReq
	if len(payload) == 0 {
		return req
	}
	// Try the flat form first.
	if err := json.Unmarshal(payload, &req); err == nil && req.AgentID != "" {
		return req
	}
	var wrapped struct {
		Args *struct {
			Request *terminalFollowReq   `json:"request"`
			AgentID string               `json:"agentId"`
			ID      WebTerminalID        `json:"id"`
			Att     TerminalAttachmentID `json:"attachmentId"`
		} `json:"args"`
	}
	if err := json.Unmarshal(payload, &wrapped); err == nil && wrapped.Args != nil {
		if wrapped.Args.Request != nil {
			return *wrapped.Args.Request
		}
		req.AgentID = wrapped.Args.AgentID
		req.ID = wrapped.Args.ID
		req.AttachmentID = wrapped.Args.Att
	}
	return req
}

// decodeRetainPayload mirrors decodeFollowPayload for the retain
// request type.
func decodeRetainPayload(payload json.RawMessage) terminalRetainReq {
	var req terminalRetainReq
	if len(payload) == 0 {
		return req
	}
	if err := json.Unmarshal(payload, &req); err == nil && req.SessionID != "" {
		return req
	}
	var wrapped struct {
		Args *struct {
			Request   *terminalRetainReq `json:"request"`
			SessionID string             `json:"sessionId"`
			ID        WebTerminalID      `json:"id"`
		} `json:"args"`
	}
	if err := json.Unmarshal(payload, &wrapped); err == nil && wrapped.Args != nil {
		if wrapped.Args.Request != nil {
			return *wrapped.Args.Request
		}
		req.SessionID = wrapped.Args.SessionID
		req.ID = wrapped.Args.ID
	}
	return req
}

// suppress unused-import warnings if helpers above are pruned.
var (
	_ = time.Now
)
