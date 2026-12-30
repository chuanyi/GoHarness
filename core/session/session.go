// Package session is the Go port of @deepseek-ai/dsh-session: an append-only
// lossless-JSON event log per session (the durable source of truth) plus the
// surface projection that folds the log into model-visible messages.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// SessionCreated fires when a session is prepared (dsh session/created).
var SessionCreated = cordis.NewEmitEvent[CreatedPayload]("session/created")

// SessionDisposed fires when a session is disposed (dsh session/disposed).
var SessionDisposed = cordis.NewEmitEvent[DisposedPayload]("session/disposed")

// InternalDispatch fires once per session.Append — a cross-cutting
// seam that invariant companions subscribe to. dsh has a similar
// `internal/dispatch` event (dsh internal/dispatch is described in
// packages/runtime-diagnostics/invariants/src/index.ts:36-40:
//
//	"ctx.on('internal/dispatch', (_mode, eventName, args) => {
//	    if (eventName !== 'session/event') return
//	    validateEvent(event, fail)
//	}, { global: true })"). The go-harness port is a typed
//
// payload rather than the dsh variadic args tuple so companion
// installers don't need to unpack positional fields.
var InternalDispatch = cordis.NewEmitEvent[DispatchPayload]("session/internal-dispatch")

// DispatchPayload is the internal/disDispatch seam payload.
// DshMode is reserved for future cross-mode dispatch variants
// (today only "session/event" goes through this seam). Event
// is the appended session event, identical to the SessionEvent
// payload's Event field.
type DispatchPayload struct {
	SessionID string
	Event     Event
}

// SessionEvent is the firehose: one event per log append (dsh session/event).
var SessionEvent = cordis.NewEmitEvent[EventPayload]("session/event")

// FlushEvent is the session/flush durability checkpoint signal (dsh
// session/flush, parallel mode). Observers enqueue persistence work and
// return immediately — gocordis parallel listeners run under the scheduler
// lock and must not block or call context APIs.
var FlushEvent = cordis.NewParallelEvent[struct{}]("session/flush")

// CreatedPayload is the session/created payload.
type CreatedPayload struct {
	Session *Session
	Header  Header
}

// DisposedPayload is the session/disposed payload.
type DisposedPayload struct {
	SessionID string
}

// EventPayload is the session/event payload.
type EventPayload struct {
	SessionID string
	Event     Event
}

// Header is the immutable validated session metadata (dsh SessionHeader).
// ParentSession/Origin/DelegationDepth/SeedLength arrive with the subagent
// seam (Phase 3): they record durable lineage and the recursion budget, so a
// resumed child cannot delegate as if it were top-level (dsh
// childSessionMeta).
type Header struct {
	Version   int    `json:"version"`
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"` // unix epoch milliseconds
	Cwd       string `json:"cwd,omitempty"`
	// ParentSession is the durable direct-parent session id (dsh
	// header.parentSession; top-level sessions omit it).
	ParentSession string `json:"parentSession,omitempty"`
	// Origin classifies the session's product origin (dsh header.origin;
	// "subagent" marks a session-backed subagent child).
	Origin string `json:"origin,omitempty"`
	// DelegationDepth is the durable recursion depth (dsh
	// header.delegationDepth; 0 = top-level, omitted on the wire).
	DelegationDepth int `json:"delegationDepth,omitempty"`
	// SeedLength is how many leading log events were inherited from the
	// parent's log (dsh header.seedLength; 0 = fresh, omitted on the wire).
	SeedLength int `json:"seedLength,omitempty"`
	// AgentPreset is the resolved agent-presets id joined at agent
	// creation (dsh header.agentPreset). Empty for bare agents (no
	// preset joined); consumed by the session-controller projection
	// cell so the UI can render the preset label in the session header.
	AgentPreset string `json:"agentPreset,omitempty"`
}

// Event is one entry of the durable log (the dsh SessionEvent envelope).
// SurfaceOp marks the three message-producing event types with the surface
// operation the client conversation view requires: without surfaceOp:'append'
// the official UI never renders user/assistant/tool-result messages
// (isAppendSurfaceEvent in dsh-session/surface). Replace ops shadow a prior
// surface range (compaction checkpoints).
type Event struct {
	Seq       int64              `json:"seq"`
	Time      int64              `json:"time"` // unix epoch milliseconds
	Type      string             `json:"type"`
	Data      losslessjson.Value `json:"data"`
	SurfaceOp SurfaceOp          `json:"surfaceOp,omitempty"`
	// SourceEventSeqs cites the prior log entries a replacement shadows
	// (dsh sourceEventSeqs provenance; required on replace ops).
	SourceEventSeqs []int64 `json:"sourceEventSeqs,omitempty"`
}

// Session is one append-only event log. Append is the hot path: the data is
// materialized through the lossless policy, the event is stored, and the
// firehose fires.
type Session struct {
	store *Store

	mu      sync.Mutex
	header  Header
	events  []Event
	surface surfaceState // incremental fold (surface.go)
	// seenMessageIDs indexes the durable message ids already in the log, so
	// a duplicate can never enter it (message_id.go).
	seenMessageIDs map[string]bool
}

// ID returns the session id.
func (s *Session) ID() string { return s.header.ID }

// Header returns the session metadata.
func (s *Session) Header() Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.header
}

// estEventBytes is the rough Go-heap cost of one session.Event including
// the losslessjson.Value (any) payload. The 1500 B/event figure is a
// conservative upper bound (history: 313812 events / 319 MB ≈ 1018 B/event;
// the extra headroom absorbs variance from tool-use blocks, image blocks,
// and large user-message content). Diagnostic surface only — never the
// hot path; runtime memory reality is verified against pprof alloc_space.
const estEventBytes = 1500

// estSeenMessageIDBytes is the rough Go-heap cost of one
// seenMessageIDs entry (string key + bool value + map-bucket overhead).
const estSeenMessageIDBytes = 60

// EventsCount returns the number of durable events in the log (cheap;
// diagnostic surface used by host.runtimeStats and topSessions).
func (s *Session) EventsCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// Bytes estimates the Session's Go-heap footprint (events +
// seenMessageIDs). Zero-allocation; runs in O(1) on session state.
// Diagnostic only — never invoked from session/event firehose.
func (s *Session) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	nEvents := int64(len(s.events))
	nIDs := int64(len(s.seenMessageIDs))
	return nEvents*estEventBytes + nIDs*estSeenMessageIDBytes
}

// SetAgentPreset stamps the resolved preset id onto the session
// header (dsh header.agentPreset). Phase 2 callers invoke this
// during AgentRegistry.CreateWith before publication; the projection
// layer reads the field for the session/control baseline.
func (s *Session) SetAgentPreset(id string) {
	// Workflow children can already be visible to checkpoint readers.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.header.AgentPreset = id
}

// Append records one event and returns it (dsh Session.append). Surface
// eligible types get the "append" surfaceOp automatically; a surface-plan
// violation fails the append before anything is written (dsh validates the
// candidate before log admission).
func (s *Session) Append(typ string, data any) Event {
	ev, err := s.appendChecked(typ, data, SurfaceOp{Append: surfaceEligibleTypes[typ]}, nil)
	if err != nil {
		// The plan failed: nothing was written (dsh append throws).
		panic(fmt.Sprintf("session: append rejected: %v", err))
	}
	return ev
}

// AppendSurface records a surface event with an explicit operation (replace
// checkpoints; dsh session.append with a surfaceOp marker).
func (s *Session) AppendSurface(typ string, data any, op SurfaceOp, sources []int64) (Event, error) {
	return s.appendChecked(typ, data, op, sources)
}

// appendChecked validates the surface transition before writing the event.
func (s *Session) appendChecked(typ string, data any, op SurfaceOp, sources []int64) (Event, error) {
	value, err := losslessjson.Marshal(data)
	if err != nil {
		// Not losslessly serializable: materialize the failure itself so the
		// log never breaks the invariant silently.
		value = []byte(`{"error":"session: append data not lossless-JSON serializable: ` + err.Error() + `"}`)
	}
	v, err := losslessjson.Unmarshal(value)
	if err != nil {
		panic(fmt.Sprintf("session: internal marshal/unmarshal mismatch: %v", err))
	}
	s.mu.Lock()
	ev := Event{Seq: int64(len(s.events)), Time: time.Now().UnixMilli(), Type: typ, Data: v, SurfaceOp: op, SourceEventSeqs: sources}
	// 入日志前验证 surface 转移（dsh validateNext）：违规直接拒绝，折叠
	// 状态永不进入半损坏形态。
	probe := s.surface
	if err := probe.foldAppend(ev); err != nil {
		s.mu.Unlock()
		return Event{}, err
	}
	s.surface = probe
	// The surface transition is legal; now guarantee the id is unique in
	// this log before the event becomes durable (message_id.go).
	s.claimMessageID(&ev)
	s.events = append(s.events, ev)
	store := s.store
	s.mu.Unlock()
	s.emitAppend(store, ev)
	return ev, nil
}

func (s *Session) emitAppend(store *Store, ev Event) {
	if store != nil {
		// SessionEvent is the typed firehose consumers subscribe
		// to (session-projection, plan-mode, etc). InternalDispatch
		// is the cross-cutting seam invariant companions hook to
		// (mirrors dsh `internal/dispatch`). Both fire after the
		// surface transition is committed; InternalDispatch runs
		// first so an InvariantFailure panic aborts the in-flight
		// emit before downstream listeners observe the event.
		cordis.Emit(store.ctx, InternalDispatch, DispatchPayload{SessionID: s.header.ID, Event: ev})
		cordis.Emit(store.ctx, SessionEvent, EventPayload{SessionID: s.header.ID, Event: ev})
	}
}

// Events returns a snapshot copy of the log.
func (s *Session) Events() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Event(nil), s.events...)
}

// SurfaceNodes returns the current surface event seqs in model-visible order
// (dsh SessionSurface.nodes).
func (s *Session) SurfaceNodes() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.surface.nodes...)
}

// ReplaceGeneration returns the monotonic count of committed positional
// replacements (dsh SessionSurface.replaceGeneration).
func (s *Session) ReplaceGeneration() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.surface.replaceGeneration
}

// Surface folds the current surface nodes into model-visible messages (dsh
// SessionSurface): user/message and assistant/message pass through;
// tool/result events carry their ToolResultMessage wrapper; a legacy flat
// tool/result falls back to tool/call correlation by call id.
//
// 损坏事件（decode 失败 / legacy 形状缺 callId）：插入占位 tool 消息并 logger.Warn
// 暴露 seq，绝不静默 continue —— 后者会让 assistant.tool_calls 失去响应，
// 触发 DeepSeek "insufficient tool messages following tool_calls message" 400。
// 占位 isError=true + 显著文本让模型感知损坏，前一条 assistant tool_call.id
// 兜底让 wire 上 tool_call_id 不空（最坏情况兜不到时退化为空 call_id，DeepSeek
// 仍 400，但 logger 留下 seq 可查源事件）。
func (s *Session) Surface() []llm.Message {
	msgs, _ := s.surfaceWithSeqs()
	return msgs
}

// surfaceWithSeqs is Surface plus each message's source event seq, with the
// durable image/offload decisions applied (image_offload.go).
func (s *Session) surfaceWithSeqs() ([]llm.Message, []int64) {
	s.mu.Lock()
	nodes := append([]int64(nil), s.surface.nodes...)
	events := s.events
	s.mu.Unlock()
	out := make([]llm.Message, 0, len(nodes))
	seqs := make([]int64, 0, len(nodes))
	pending := map[string]Event{} // callID -> tool/call event（旧平铺形状兜底）
	for _, seq := range nodes {
		if seq < 0 || seq >= int64(len(events)) {
			continue // 防御：损坏的折叠节点不产生消息
		}
		ev := events[seq]
		switch ev.Type {
		case "system/message":
			// Intentionally not appended to the LLM-visible surface:
			// the agent loop forwards the system prompt to the provider
			// via Options.System (core/agent-loop/loop.go:963) and most
			// providers map that to the canonical system slot. Doubling
			// up here would deliver the prompt twice. The fold still
			// keeps the seq in s.surface.nodes so replays and the
			// front-end `inspectSystemPrompt` see the prompt history.
			continue
		case "user/message":
			var msg llm.Message
			if decodeEvent(ev, &msg) {
				seqs = append(seqs, seq)
				out = append(out, msg)
			}
		case "assistant/message":
			var payload struct {
				Message llm.Message `json:"message"`
			}
			if decodeEvent(ev, &payload) {
				seqs = append(seqs, seq)
				out = append(out, payload.Message)
			}
		case "tool/call":
			var call struct {
				CallID    string             `json:"callId"`
				Name      string             `json:"name"`
				Arguments losslessjson.Value `json:"arguments"`
			}
			if decodeEvent(ev, &call) && call.CallID != "" {
				pending[call.CallID] = ev
			}
		case "tool/result":
			// dsh 形状：data.message 是完整的 ToolResultMessage。
			var res struct {
				CallID  string      `json:"callId"`
				Message llm.Message `json:"message"`
			}
			if !decodeEvent(ev, &res) {
				s.logCorruptToolResult("decode failed", ev.Seq)
				seqs = append(seqs, seq)
				out = append(out, llm.NewToolResultMessage(
					lastAssistantToolCallID(out),
					[]llm.ContentBlock{llm.NewTextBlock(corruptToolResultText(ev.Seq))},
					true,
				))
				continue
			}
			if res.Message.ID != "" {
				seqs = append(seqs, seq)
				out = append(out, llm.UpgradeLegacyToolResult(res.Message))
				continue
			}
			// 兼容旧平铺形状：缺 callId 同样产废。
			if res.CallID == "" {
				s.logCorruptToolResult("legacy shape missing callId", ev.Seq)
				seqs = append(seqs, seq)
				out = append(out, llm.NewToolResultMessage(
					lastAssistantToolCallID(out),
					[]llm.ContentBlock{llm.NewTextBlock(corruptToolResultText(ev.Seq))},
					true,
				))
				continue
			}
			seqs = append(seqs, seq)
			out = append(out, llm.NewToolResultMessage(
				res.CallID, resultContent(ev), resultIsError(ev)))
		}
	}
	return applyOffloadMarks(out, seqs, events), seqs
}

// logCorruptToolResult reports a tool/result event whose decode / shape was
// unusable. The seq is the durable log coordinate the user can grep to find
// the source event and run a repair tool. Silent corruption was the root
// cause of DeepSeek "insufficient tool messages" 400s (CLAUDE.md §6: never
// silently drop the message that closes a contract).
func (s *Session) logCorruptToolResult(reason string, seq int64) {
	if s.store == nil || s.store.ctx == nil {
		return
	}
	s.store.ctx.Logger("session").Warn(
		"session.Surface: tool/result unusable; emitting placeholder",
		"reason", reason,
		"seq", seq,
		"session", s.header.ID,
	)
}

// corruptToolResultText is the visible content the model sees for an
// emitted placeholder. seq 写在文本里：模型把它当真实 tool 输出对待，user
// 在回放里能看到这是占位、grep seq 找到源事件。
func corruptToolResultText(seq int64) string {
	return fmt.Sprintf("[tool result history corrupted; seq=%d]", seq)
}

// lastAssistantToolCallID scans backwards through already-emitted messages
// for the most recent assistant tool_call block id. Used as the
// tool_call_id on a placeholder when the real tool/result event was
// unreadable — best-effort so the wire shape is valid; falls back to ""
// when no preceding tool_call exists, in which case DeepSeek strict mode
// will still 400 (we choose visible failure over silent corruption).
func lastAssistantToolCallID(out []llm.Message) string {
	for i := len(out) - 1; i >= 0; i-- {
		m := out[i]
		if m.Role != llm.RoleAssistant {
			continue
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockToolCall && b.CallID != "" {
				return b.CallID
			}
		}
	}
	return ""
}

// resultContent extracts the model-facing content of a tool/result event.
func resultContent(ev Event) []llm.ContentBlock {
	var payload struct {
		Content []llm.ContentBlock `json:"content"`
	}
	if decodeEvent(ev, &payload) && len(payload.Content) > 0 {
		return payload.Content
	}
	return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("%v", ev.Data))}
}

func resultIsError(ev Event) bool {
	var payload struct {
		IsError bool `json:"isError"`
	}
	_ = decodeEvent(ev, &payload)
	return payload.IsError
}

// decodeEvent unmarshals a log event's data into v (losslessly).
func decodeEvent(ev Event, v any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// FromLog rebuilds a Session from a header and its durable events (the
// resume path). The store back-reference is nil until the session is
// Restore'd into a Store. The surface fold replays the log; a corrupt
// surface event is kept in the log but skipped by the fold (defensive —
// resume must not lose the durable record).
func FromLog(header Header, events []Event) *Session {
	s := &Session{header: header, events: append([]Event(nil), events...)}
	for i := range s.events {
		s.events[i] = upgradeLegacyEventV4(s.events[i])
		s.events[i].Seq = int64(i)
		// 重放折叠；损坏事件留在日志里但不进入 surface。
		if err := s.surface.foldAppend(s.events[i]); err != nil {
			continue
		}
	}
	s.indexMessageIDs()
	return s
}

// Store is the ctx service "sessions" (dsh SessionStore): creates, looks up,
// and lists sessions.
type Store struct {
	ctx *cordis.Context

	mu       sync.Mutex
	sessions map[string]*Session
}

// NewStore creates a store bound to ctx.
func NewStore(ctx *cordis.Context) *Store {
	return &Store{ctx: ctx, sessions: map[string]*Session{}}
}

// PrepareOptions carries creation-time session metadata.
type PrepareOptions struct {
	Cwd             string
	ParentSession   string
	Origin          string
	DelegationDepth int
	// Seed is the inherited completed-turn prefix staged into the new
	// session before any child work (dsh Session.create(id, seed); the fork
	// subagent backend). Seq numbers are renumbered to the array index —
	// the seed is contiguous from sequence zero by construction.
	Seed []Event
}

// Prepare creates a new session and fires session/created (dsh
// SessionStore.prepare; the transactional handle is a later phase). Seed
// events replay through the surface fold without firing session/event (the
// dsh detached staging Session: no observer may see a child log before the
// agent publishes it). The whole seed counts as inherited lineage.
func (st *Store) Prepare(id string, opts PrepareOptions) *Session {
	return st.PrepareWithSeed(id, opts, len(opts.Seed))
}

// PrepareWithSeed is Prepare with an explicit lineage boundary: the first
// lineageSeed staged events are the inherited parent prefix (dsh
// header.seedLength), and any following staged events — typically one
// subagent descriptor — are the child's own. The subagent seam uses this
// because a continuable child's descriptor rides the creation seed yet
// belongs to the child's own suffix for fold purposes.
func (st *Store) PrepareWithSeed(id string, opts PrepareOptions, lineageSeed int) *Session {
	header := Header{
		Version:         0,
		ID:              id,
		CreatedAt:       time.Now().UnixMilli(),
		Cwd:             opts.Cwd,
		ParentSession:   opts.ParentSession,
		Origin:          opts.Origin,
		DelegationDepth: opts.DelegationDepth,
		SeedLength:      lineageSeed,
	}
	s := &Session{store: st, header: header}
	for i, ev := range opts.Seed {
		ev = upgradeLegacyEventV4(ev)
		ev.Seq = int64(i)
		// 重放折叠；损坏的 seed 事件在入日志前即被拒绝（dsh 在
		// Session.create 里走同一 append 校验路径）。
		if err := s.surface.foldAppend(ev); err != nil {
			panic(fmt.Sprintf("session: prepare seed rejected: %v", err))
		}
		s.events = append(s.events, ev)
	}
	// Index the inherited prefix's ids so a later append cannot collide
	// with a seeded message (message_id.go).
	s.indexMessageIDs()
	st.mu.Lock()
	st.sessions[id] = s
	st.mu.Unlock()
	cordis.Emit(st.ctx, SessionCreated, CreatedPayload{Session: s, Header: header})
	return s
}

// Get resolves a session by id.
func (st *Store) Get(id string) (*Session, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s, ok := st.sessions[id]
	return s, ok
}

// List returns the live sessions (snapshot, sorted by creation order).
func (st *Store) List() []*Session {
	st.mu.Lock()
	out := make([]*Session, 0, len(st.sessions))
	for _, s := range st.sessions {
		out = append(out, s)
	}
	st.mu.Unlock()
	return out
}

// SessionFootprint is one row in the Top-N session listing exposed by
// host.runtimeStats (dsh parity: id + events + bytesMB + cwd). Diagnostic
// surface — never on the wire for production flows.
type SessionFootprint struct {
	ID      string `json:"id"`
	Events  int    `json:"events"`
	BytesMB int64  `json:"bytesMB"`
	Cwd     string `json:"cwd,omitempty"`
}

// Bytes sums the Go-heap footprint of every live session in this store.
// Cheap O(N_sessions) walk; allocates nothing (reuses Store.List snapshot).
func (st *Store) Bytes() int64 {
	var sum int64
	for _, s := range st.List() {
		sum += s.Bytes()
	}
	return sum
}

// TopSessions returns up to n live sessions ranked by Bytes descending.
// Zero-allocation aside from the result slice. n <= 0 returns nil.
func (st *Store) TopSessions(n int) []SessionFootprint {
	if n <= 0 {
		return nil
	}
	all := st.List()
	out := make([]SessionFootprint, 0, len(all))
	for _, s := range all {
		out = append(out, SessionFootprint{
			ID:      s.header.ID,
			Events:  s.EventsCount(),
			BytesMB: s.Bytes() / (1024 * 1024),
			Cwd:     s.header.Cwd,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].BytesMB > out[j].BytesMB
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// Restore registers a session rebuilt from durable storage (the resume
// path), wiring its store back-reference for event emission.
func (st *Store) Restore(s *Session) {
	st.mu.Lock()
	s.store = st
	st.sessions[s.ID()] = s
	st.mu.Unlock()
}

// Dispose removes a session and fires session/disposed.
func (st *Store) Dispose(id string) {
	st.mu.Lock()
	_, ok := st.sessions[id]
	if ok {
		delete(st.sessions, id)
	}
	st.mu.Unlock()
	if ok {
		cordis.Emit(st.ctx, SessionDisposed, DisposedPayload{SessionID: id})
	}
}

func init() { loader.Register("session", Plugin()) }

// Plugin provides the sessions service (dsh: SessionStore extends Service).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "session",
		Apply: func(ctx *cordis.Context, config any) error {
			_, err := ctx.Provide("sessions", NewStore(ctx), nil)
			return err
		},
	}
}

// CommitPermissions appends three non-surface facts atomically. A nonnegative
// cursor rejects intervening permission writes, including a switch back.
func (st *Store) CommitPermissions(ctx context.Context, s *Session, cursor int, mode, policy, preset, approvalID string) error {
	selection := map[string]any{"preset": preset}
	if approvalID != "" {
		selection["approvalId"] = approvalID
	}
	facts := []Event{
		{Type: "sandbox/mode", Data: map[string]any{"mode": mode}},
		{Type: "approval/policy", Data: map[string]any{"policy": policy}},
		{Type: "permission/preset", Data: selection},
	}
	st.mu.Lock()
	if st.sessions[s.ID()] != s {
		st.mu.Unlock()
		return fmt.Errorf("permission: session replaced")
	}
	s.mu.Lock()
	unlock := func() { s.mu.Unlock(); st.mu.Unlock() }
	if cursor > len(s.events) {
		unlock()
		return fmt.Errorf("permission: invalid cursor")
	}
	if cursor >= 0 {
		for _, ev := range s.events[cursor:] {
			switch ev.Type {
			case "sandbox/mode", "approval/policy", "permission/preset":
				unlock()
				return fmt.Errorf("permission: stale approval")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		unlock()
		return err
	}
	for i := range facts {
		facts[i].Seq = int64(len(s.events))
		facts[i].Time = time.Now().UnixMilli()
		s.events = append(s.events, facts[i])
	}
	unlock()
	for _, ev := range facts {
		s.emitAppend(st, ev)
	}
	return nil
}
