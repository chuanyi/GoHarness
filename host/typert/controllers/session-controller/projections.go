package sessioncontroller

// 会话投影块的统一装配点（dsh sessionProjections 的 wire 半边）。
//
// 为什么必须集中：客户端 installWindow() 拿到 session.history 的
// projections 块后调 projections.seed(block)，而 seed 会把块里没出现的
// key 全部删掉（web-dist/plugins/runtime/client.js:5795-5810，
// row.seq <= baseline.asOfSeq 时）。所以这个块必须一次带齐所有 key——
// 只发 permissions 的话，用户一打开会话，session.list 刚播下去的 title
// 立刻被抹掉。每加一个投影 key，都往这里加，不要再挂到某个领域助手上。
//
// 改造（P1-7）：title / todos 改为 ctx.sessionProjections 的 fold unit；
// permission 仍走 presets adapter（不是 log fold）。onChanged 钩子把每
// 个 unit 的 view 推到 session/projection 帧。

import (
	"go-harness/core/agent"
	"go-harness/core/agent-loop"
	"go-harness/core/attachment"
	"go-harness/core/goal"
	planmode "go-harness/core/plan-mode"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	sessiontitle "go-harness/core/session-title"
	"go-harness/core/subagent"
	"go-harness/core/subagent-model-selection"
	todo "go-harness/core/todo"
	gateway "go-harness/host/typert/gateway"
)

// subagentOrigin is the only origin value the client wire schema accepts.
const subagentOrigin = "subagent"

// projectionValues collects every projection cell a session currently has.
// Missing cells are simply absent (the client keeps whatever it has for
// keys the host does not know about).
func (sc *Controller) projectionValues(sess *session.Session) map[string]any {
	values := map[string]any{}
	// Fold units: title + todos + tokenUsage + contextBreakdown +
	// subagentModelSelection are served from the registry. Missing keys
	// mean no unit registered yet — leave them out and the client keeps
	// the previously-served value.
	//
	// Phase 2 #3: token-meter registers tokenUsage + contextBreakdown units
	// (plugin.go:47-52) and folds assistant/chunk + assistant/message
	// events, but session-controller never asked the registry for them —
	// data was computed and discarded. Adding the two keys surfaces them
	// on the wire (the dsh ui-subagent reads summary.projectionValues?.
	// tokenUsage at SubagentHeaderLineage.tsx:307).
	if sc.projections != nil {
		snap := sc.projections.Snapshot(sess, []string{
			"title",
			"todos",
			"tokenUsage",
			"contextBreakdown",
			// contextPressure drives the composer context meter (dsh
			// token-meter); sessionStats the stats pills and turnOutline
			// the chat turn rail beyond the loaded window.
			"contextPressure",
			"sessionStats",
			"turnOutline",
			subagentmodelselection.ProjectionKey,
			// modelSelection drives the browser composer model seat.
			// Without this key faceOf('modelSelection') stays undefined
			// and the front-end ModelDirectory.syncInputs treats the
			// catalog as still loading — see
			// docs/diagnostics/2026-09-model-loading.md.
			agent.ModelSelectionProjectionKey,
			// goal drives the browser GoalBar + ui-goal composer dock.
			// Phase 3b-β-2 wires the projection cell so session.history
			// always carries a current/null goal value; the read side
			// never travels through the goals/* wire RPCs (dsh design
			// invariant — see web-frontend/packages/host/apiproxy/lib/
			// types/api/goals.d.ts:1-10).
			goal.ProjectionKey,
			// plan drives the browser PlanModeControl chip + the
			// plan:policy system-prompt section. dsh plan-mode fold
			// (plan-mode/src/index.ts:131-163). One key per session;
			// absence means plan mode is not composed.
			planmode.ProjectionKey,
			// turnBoundary drives the plan-mode open-turn gate and
			// the browser's turn cursor. dsh packages/core/agent-loop/
			// src/index.ts:42-94 — registered here so the cell is
			// available to plan-mode's hasOpenTurn probe (without it,
			// Set() always commits immediately and the queued
			// branch of the state machine is dead code).
			agentloop.TurnBoundaryProjectionKey,
			// inbox drives the 0.1.7 queue rows. The live push frames
			// alone are not enough: a session opened (or reopened after a
			// restart) with pending input learns it only from this
			// snapshot / baseline.
			agentloop.InboxProjectionKey,
			// Subagent discovery (dsh subagent projections): the parent's
			// direct-child catalog drives the header child tree and child
			// navigation; a child's identity (mode) and timing drive its
			// view (composer vs read-only record, duration).
			subagent.CatalogProjectionKey,
			subagent.IdentityProjectionKey,
			subagent.TimingProjectionKey,
		})
		for k, v := range snap.Values {
			values[k] = v
		}
	}
	// Permission is service-select, not a log fold; read from the
	// presets service.
	if sc.permissions != nil {
		if sel, ok := sc.permissions.SelectFor(sess.ID()); ok {
			values["permissions"] = sel
		}
	}
	// agentPreset is a header field, not a log fold; reads the value
	// Phase 2 stamped onto session.Header().AgentPreset during
	// AgentRegistry.CreateWith. Empty string is the bare-agent
	// sentinel; the cell is omitted so clients keep their prior
	// value (matches the title / todos omit-missing-key policy).
	if ap := sess.Header().AgentPreset; ap != "" {
		values["agentPreset"] = ap
	}
	// imageLimits is the dsh SessionAttachmentLimits projection
	// (packages/api/session-controller/src/list.ts:98-110). The wire
	// schema carries the byte + count + media-type allow-list so the
	// composer can show "max N images" hints before the user attaches.
	// We only emit when an attachment store is mounted; otherwise the
	// dsh wire rejects a null viewSchema (see CLAUDE.md §2 — leave
	// the key out instead of sending a zero/empty value).
	if sc.ctx != nil {
		if _ = attachment.Provider(sc.ctx); sc.ctx != nil && attachment.Provider(sc.ctx) != nil {
			values["imageLimits"] = attachmentLimitsToMap(attachment.DefaultImageLimits())
		}
	}
	return values
}

// attachmentLimitsToMap mirrors the dsh imageLimits wire shape
// (ImageAttachmentLimits): the composer reads the values back through
// the same keys.
func attachmentLimitsToMap(l attachment.ImageLimits) map[string]any {
	types := make([]string, 0, len(l.MediaTypes))
	for _, m := range l.MediaTypes {
		types = append(types, string(m))
	}
	return map[string]any{
		"maxImageBytes":        l.MaxImageBytes,
		"maxImagesPerMessage":  l.MaxImagesPerMessage,
		"maxMessageImageBytes": l.MaxMessageImageBytes,
		"maxImagePixels":       l.MaxImagePixels,
		"maxImageDimension":    l.MaxImageDimension,
		"mediaTypes":           types,
	}
}

// projectionsFor returns the session's projection block for session.history
// (dsh history tail-page projections).
func (sc *Controller) projectionsFor(sess *session.Session) (map[string]any, bool) {
	values := sc.projectionValues(sess)
	if len(values) == 0 {
		return nil, false
	}
	return map[string]any{"asOfSeq": tailSeq(sess), "values": values}, true
}

// listProjectionHints returns the projection hints block for a session.list
// row or api-session/added summary (dsh 0.1.7 SessionProjectionHints). A
// live session's block comes from the host registry, so its asOfSeq is in
// the connection's sequence space: kind "sequenced". The client's
// SessionManager.applyListBlock rejects a block without kind
// ("unreachable variant in session list projection block kind: undefined").
// session.history / follow baselines keep the kind-less projectionsFor shape.
func (sc *Controller) listProjectionHints(sess *session.Session) (map[string]any, bool) {
	block, ok := sc.projectionsFor(sess)
	if !ok {
		return nil, false
	}
	block["kind"] = "sequenced"
	return block, true
}

// broadcastProjectionInitFor sends one `projection` frame per registered
// fold-unit key for the session. Init state isn't surfaced by
// OnChanged (fold-units never fire OnChanged for cell.state at the
// init value), so a brand-new session — created after the
// session/control baseline was already sent and before any event lands
// — would leave the FE's projectionStore empty for that session until
// a follow-stream snapshot arrives. The ModelDirectory.syncInputs loop
// in ui-model-selection/directory.ts treats projected===undefined as
// "still loading" and pins the trigger label to "正在加载模型…".
// Pushing init frames here closes the timing window by seeding the
// store immediately on session.create, regardless of whether
// session/follow has opened yet.
//
// Wire shape mirrors registerProjectionBroadcaster: bare `projection`
// tag, `seq` from tailSeq. The FE's projectionStore.apply higher-seq-wins
// rule lets the follow-stream snapshot override these init frames later.
func (sc *Controller) broadcastProjectionInitFor(sess *session.Session) {
	if sc.projections == nil || sc.gateway == nil || sess == nil {
		return
	}
	// dsh 0.1.7 SessionManager.handleControlFrame decodes a projection
	// frame's seq with the strict SessionSeq (>= 0) and fails the whole
	// session/control stream on -1, dropping every later projection update.
	// An event-less session is seeded by the api-session/added summary
	// instead (its `sequenced` list block accepts asOfSeq -1), so only a
	// session that already has events gets init frames here — the same
	// seq >= 0 guard registerProjectionBroadcaster applies.
	seq := tailSeq(sess)
	if seq < 0 {
		return
	}
	values := sc.projectionValues(sess)
	if len(values) == 0 {
		return
	}
	for key, value := range values {
		gateway.PublishHostFrame(map[string]any{
			"type":      "projection",
			"sessionId": sess.ID(),
			"key":       key,
			"value":     value,
			"seq":       seq,
		})
	}
}

// tailSeq is the log's last event seq, or -1 for an empty log.
func tailSeq(sess *session.Session) int64 {
	events := sess.Events()
	if len(events) == 0 {
		return -1
	}
	return events[len(events)-1].Seq
}

// addLineage attaches a session's subagent lineage to one wire row.
// origin is typed on the wire as literal("subagent").optional().
func addLineage(row map[string]any, header session.Header) {
	if header.ParentSession != "" {
		row["parentSessionId"] = header.ParentSession
	}
	if header.Origin == subagentOrigin {
		row["origin"] = subagentOrigin
	}
}

// addTitleProjection attaches the title projection block to one session.list
// row of a persisted (header-only) session. The block is read from the
// persisted listing, not the live registry, so kind is "cached" and asOfSeq
// is the stored record's own watermark (dsh 0.1.7 SessionProjectionHints).
func addTitleProjection(item map[string]any, title string, asOfSeq int64) {
	if title == "" {
		return
	}
	if asOfSeq < -1 {
		asOfSeq = -1
	}
	item["projections"] = map[string]any{
		"kind":    "cached",
		"asOfSeq": asOfSeq,
		"values":  map[string]any{"title": title},
	}
}

// registerBuiltinProjections installs the title + todos fold units on
// the registry. Permission is NOT a fold (it's a service-select on
// per-session config), so it stays in the adapter path of
// `projectionValues`. Call from Apply once the registry is available.
func (sc *Controller) registerBuiltinProjections() {
	if sc.projections == nil {
		return
	}
	if _, err := sc.projections.Register(titleProjectionDef()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register title unit", "error", err.Error())
	}
	if _, err := sc.projections.Register(todosProjectionDef()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register todos unit", "error", err.Error())
	}
	if _, err := sc.projections.Register(subagentmodelselection.PolicyProjectionDefinition()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register subagent-model-selection unit", "error", err.Error())
	}
	// modelSelection drives the browser composer model seat. Without this
	// unit faceOf('modelSelection') stays undefined and the front-end
	// ModelDirectory.syncInputs treats the catalog as still loading,
	// pinning the dropdown at "正在刷新模型列表…" — see
	// docs/diagnostics/2026-09-model-loading.md.
	if _, err := sc.projections.Register(agent.ModelSelectionProjectionDefinition()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register modelSelection unit", "error", err.Error())
	}
	// goal drives the browser GoalBar + ui-goal composer dock
	// (Phase 3b-β-2). The unit reads goal/change events out of the
	// session log; the cell is omitted when no goal is current so the
	// browser keeps its previously-served value (the goal bar shows
	// the previous goal or its absence — never an undefined).
	if _, err := sc.projections.Register(goal.ProjectionDefinition()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register goal unit", "error", err.Error())
	}
	// plan drives the browser PlanModeControl chip (Phase 4 plan-mode
	// port). The unit reads plan/mode + command/run(commandId=plan) +
	// command/done + request/header events and exposes the current
	// {active, pending} view; absence means plan mode is not composed.
	if _, err := sc.projections.Register(planmode.ProjectionDefinition()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register plan unit", "error", err.Error())
	}
	// turnBoundary drives plan-mode's hasOpenTurn probe and the
	// browser's turn cursor. dsh packages/core/agent-loop/src/index.ts:
	// 42-94 emits turn/start + turn/end + step/start + step/end events
	// from the loop; the fold unit reads them out of the session log
	// and exposes {openTurnStartSeq, lastStepStartSeq, lastStepBoundary,
	// lastTurn}. plan-mode consumes openTurnStartSeq to decide
	// between Set()'s committed (between turns) and queued
	// (in-turn) branches; without this projection, queued is
	// unreachable — manifest §4 entry 5.7.
	if _, err := sc.projections.Register(agentloop.TurnBoundaryProjectionDefinitionForTest()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register turnBoundary unit", "error", err.Error())
	}
	// inbox drives the 0.1.7 browser queue (queued rows with edit / remove
	// / steer, Cmd/Ctrl+Enter steer-all): it reads only this projection,
	// folded from the loop's durable agent/inbox/spliced events.
	if _, err := sc.projections.Register(agentloop.InboxProjectionDefinition()); err != nil {
		sc.ctx.Logger().Warn("session-controller: register inbox unit", "error", err.Error())
	}
	for _, def := range []sessionproj.ProjectionDefinition{
		subagent.CatalogProjectionDefinition(),
		subagent.IdentityProjectionDefinition(),
		subagent.TimingProjectionDefinition(),
	} {
		if _, err := sc.projections.Register(def); err != nil {
			sc.ctx.Logger().Warn("session-controller: register subagent unit", "key", def.Key, "error", err.Error())
		}
	}
}

// titleProjectionDef defines the "title" projection unit. The unit's
// state is the last observed title (or empty); the view is the title
// string. The fold state stays stable across irrelevant events so the
// reference-equality gate suppresses view recomputation.
func titleProjectionDef() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "title",
		StateVersion: 1,
		Init: func(_ session.Header) any {
			return ""
		},
		Apply: func(state any, ev session.Event) any {
			// Stable across irrelevant events — same string reference.
			if t := sessiontitle.TitleOf(ev); t != "" {
				return t
			}
			if existing, ok := state.(string); ok {
				return existing
			}
			return ""
		},
		View: func(state any) any {
			s, _ := state.(string)
			return s
		},
	}
}

// todosProjectionDef defines the "todos" projection unit. The unit's
// state is the most recent `todo/write` payload (the canonical whole
// list), cleared to nil on `turn/start`. Every other event returns the
// same state reference so the drive's reference-equality gate
// suppresses view recomputation.
func todosProjectionDef() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "todos",
		StateVersion: 2,
		Init: func(_ session.Header) any {
			return nil
		},
		Apply: func(state any, ev session.Event) any {
			switch ev.Type {
			case todo.WriteEventType:
				data, ok := ev.Data.(map[string]any)
				if !ok {
					return state
				}
				return data["todos"]
			case "turn/start":
				return nil
			default:
				return state
			}
		},
		View: func(state any) any {
			return state
		},
	}
}

// registerProjectionBroadcaster subscribes to the registry's change
// feed and broadcasts each changed unit as a session/projection frame.
// The frame is what `session/control` and `session/follow` consumers
// forward to the client (see stream.go).
func (sc *Controller) registerProjectionBroadcaster() {
	if sc.projections == nil {
		return
	}
	sc.projections.OnChanged(func(sess *session.Session, key string, value any, seq int64) {
		if seq < 0 {
			return
		}
		// dsh parity (packages/api/session-controller/src/control.ts:27-34):
		// the wire frame type for projection changes is the bare
		// 'projection' (NOT 'session/projection'). The browser's
		// SessionManager.handleControlFrame discriminates on the bare
		// tag and ignores anything else — see
		// session-controller/client/sessions/manager.ts:658-666.
		// Sending 'session/projection' here made every live update a
		// no-op; the trigger label stayed stale because
		// projectionStore.apply never fired.
		gateway.PublishHostFrame(map[string]any{
			"type":      "projection",
			"sessionId": sess.ID(),
			"key":       key,
			"value":     value,
			"seq":       seq,
		})
	})
}

// normalizeHistoryEvent normalizes an event for the wire.
//
// The row MUST carry the same fields as the live follow frame — in
// particular surfaceOp and sourceEventSeqs. The client folds history
// through isAppendSurfaceEvent (web-frontend/packages/core/session/src/
// surface.ts:51 + packages/api/session-controller/src/history.ts:301):
// a user/assistant/tool-result row without surfaceOp:'append' is skipped
// outright, so dropping the marker renders a restored session as an empty
// (or single-message) conversation while the live session looks fine.
// serializeEventForFollow is the one serializer for both paths.
//
// On top of that: subagent children post-max-tokens emit usage-only
// messages whose content may be nil; serializing nil → JSON null breaks
// the client's zod array check. Force content to [] so the row validates.
func normalizeHistoryEvent(ev session.Event) map[string]any {
	if ev.Type == "assistant/message" {
		if m, ok := ev.Data.(map[string]any); ok {
			if msg, ok := m["message"].(map[string]any); ok && msg["content"] == nil {
				msg["content"] = []any{}
			}
		}
	}
	return serializeEventForFollow(ev)
}

// publishSessionAdded emits an `api-session/added` event carrying the
// session's SessionSummary so the FE's SessionManager.handleSessionAdded
// (web-frontend .../sessions/manager.ts:709) merges the row into
// `sessions.byId` BEFORE the next session.list refresh lands.
//
// Why this exists: dsh web-frontend/packages/client/ui-sidebar-files
// reads `sessions.byId[sessionId]?.cwd` to render the workspace file
// tree. session.list returns cwd for every row, but the FE only
// refreshes session.list on Host-reconnect (`handleConnected`,
// manager.ts:789-799). Between session.create and the next
// reconnect, `byId[id]` is whatever `recordMutation` upserted at
// create time — and the upsert path (manager.ts:560-569) only fills
// cwd when the caller passed `opts.cwd`. connectWorkspace in
// navigation.ts:128 calls `sessions.create({ workspaceId })` (no
// cwd), so a freshly-created workspace session lands in byId
// without cwd → FilesBody shows "这个会话没有工作区目录" until
// the next reconnect.
//
// Emitting `api-session/added` with cwd closes the gap without
// touching the rsync'd FE. The handler's `mergeSummary` adds fields
// it lacks and never overwrites list-refresh data (manager.ts:619-625)
// so this is a strict subset-superset merge.
//
// Wire shape (dsh SessionSummary, types.ts:163-172):
//
//	{
//	  sessionId, updatedAt, running, blank,
//	  parentSessionId?, origin?, cwd?, projections?
//	}
//
// `projections` mirrors `session.list` row shape: `{"asOfSeq",
// "values"}` from the per-session projection registry. The
// fold-unit keys (title, todos, tokenUsage, contextBreakdown,
// subagentModelSelection, modelSelection, goal, plan) match
// `projectionValues` so the FE's handleSessionAdded projects seed
// applies every fold-unit at the correct asOfSeq.
func (sc *Controller) publishSessionAdded(sess *session.Session) {
	if sess == nil {
		return
	}
	if sc.gateway == nil {
		return
	}
	header := sess.Header()
	agentAvailable := false
	if sc.agents != nil {
		_, agentAvailable = sc.agents.Get(sess.ID())
	}
	summary := map[string]any{
		"sessionId":      sess.ID(),
		"updatedAt":      header.CreatedAt,
		"running":        false, // brand-new session — agent not started yet
		"agentAvailable": agentAvailable,
		"blank":          true,
	}
	if header.Cwd != "" {
		summary["cwd"] = header.Cwd
	}
	if header.ParentSession != "" {
		summary["parentSessionId"] = header.ParentSession
	}
	if header.Origin == subagentOrigin {
		summary["origin"] = subagentOrigin
	}
	if block, ok := sc.listProjectionHints(sess); ok {
		summary["projections"] = block
	}
	gateway.GlobalEventForwarder().PublishEmit("api-session/added", []any{summary})
}
