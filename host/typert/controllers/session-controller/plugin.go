package sessioncontroller

// session-controller Plugin entry point. Defines the Controller struct
// (which holds session-controller's state) and Plugin() that wires the
// controller into the typert-gateway.

import (
	"fmt"
	"log/slog"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	agentdefaultmodel "go-harness/core/agent-default-model"
	agentpresets "go-harness/core/agent-presets"
	"go-harness/core/credentials"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/skill"
	gateway "go-harness/host/typert/gateway"
	"go-harness/infra/httpserver"
	commands "go-harness/interaction/commands"
	presets "go-harness/interaction/permission-presets"
	"go-harness/llm/llm"
)

// Controller is session-controller's state holder. It carries the
// dependencies the controller looks up once at Apply() time, the resume
// index (Step 5 migration of apiproxy's resumeIndex), and the gateway
// reference used to register endpoints.
type Controller struct {
	creating     sync.Map // session IDs currently being created by RPC
	ctx          *cordis.Context
	followLogger *slog.Logger
	gateway      *gateway.Gateway
	sessions     *session.Store
	persistence  *persistence.Store
	projections  *sessionproj.SessionProjectionRegistry
	agents       *agent.AgentRegistry
	llmrt        *llm.LlmRuntime
	defaultModel *agentdefaultmodel.Service
	permissions  *presets.Service
	workspaces   gateway.WorkspaceBackend
	index        *resumeIndex
	webserver    *httpserver.Server
	commands     *commands.Runtime
	credentials  credentials.Provider
	agentPresets *agentpresets.Service
	skills       *skill.Registry
	// uploads stages fileUploads receipts per session (file_uploads.go).
	uploads fileReceipts
}

func init() { loader.Register("session-controller", Plugin()) }

// Plugin returns the cordis plugin definition. cordis.yml will mount this
// in Step 7 (after Step 5/6 controllers land).
//
// Inject list: services that must be present in the cordis context before
// Apply() runs.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "session-controller",
		Inject: []string{
			"typertGateway",
			"sessions",
			"sessionPersistence",
			"sessionProjections",
			"agents",
			"webServer",
			"workspaceBackend",
			"commands",
			"credentials",
			"skills",
			// "llm" / "permission" / "settings" / "approval" /
			// "agentPresets" are optional; Apply() does graceful GetAs
			// and degrades features when absent.
		},
		Apply: func(ctx *cordis.Context, _ any) error {
			sc, err := newController(ctx)
			if err != nil {
				return err
			}
			sc.registerBuiltinProjections()
			sc.registerProjectionBroadcaster()
			sc.registerMethods()
			sc.registerStreams()
			sc.registerExport()
			sc.registerFileUploadRoute()
			sc.installWebApprovalDecider()
			sc.indexPersistedSessions(sc.persistence)
			// Bridge cordis session/event → typed host-frame broadcast.
			// Without this the agent-loop's sess.Append("assistant/chunk")
			// writes land in the durable log but never reach the browser —
			// the `session/follow` stream consumer subscribes to
			// gateway.HostFrameSubscribe (stream.go), not the cordis event
			// bus, so a session/event listener is required to forward
			// every Append into the wire. dsh equivalent:
			// session-controller/src/control.ts#onSessionEvent passes
			// (session, event) into the control/follow streams.
			if _, err := cordis.On(ctx, session.SessionEvent, func(p session.EventPayload) {
				// A prompt reached history: its upload receipts retire
				// (dsh FileUploads.observeSessionEvent).
				if id := userPromptRequestID(p.Event); id != "" {
					sc.uploads.RetireRequest(p.SessionID, id)
				}
				// dsh parity (packages/api/session-controller/src/types.ts:382-385):
				// wire frame type for follow-stream events is the bare
				// 'event' (NOT 'session/event'). The browser's
				// SessionFollowFrame union only carries the bare tag —
				// the prefixed form would fail the SessionEventEntry
				// discriminator and silently drop every appended log
				// event. The host-side follow consumer reads `seq` from
				// the broadcast envelope to order delivery; event.seq on
				// the wire stays the durable source.
				gateway.PublishHostFrame(followEventFrame(p.SessionID, p.Event))
				// Permission knob events (sandbox/mode, approval/policy,
				// permission/preset) re-shape which preset the session
				// resolves to. The `permissions` projection is a
				// service-select (presets.SelectFor), not a registry
				// fold, so registerProjectionBroadcaster never fires
				// for it. We push the recomputed select here so the Web
				// composer's PermissionSelect trigger label flips
				// immediately on a /permission switch (no next history
				// round-trip needed). The history baseline still
				// carries `permissions` for cold-open correctness
				// (see projectionsFor).
				//
				// Wire shape mirrors the fold-unit broadcaster:
				// bare `projection` tag (NOT `session/projection`),
				// key="permissions", value=full select map.
				if sc.permissions != nil && knobEventTypes[p.Event.Type] {
					if sel, ok := sc.permissions.SelectFor(p.SessionID); ok {
						gateway.PublishHostFrame(map[string]any{
							"type":      "projection",
							"sessionId": p.SessionID,
							"key":       "permissions",
							"value":     sel,
							"seq":       p.Event.Seq,
						})
					}
				}

				// Activity pulse → api-session/activity emit frame
				// (dsh packages/api/session-controller/src/index.ts:158-170,
				// bottom half). Fires whenever a user-typed message
				// (source.kind === 'user', NOT a tool result / model
				// response / plugin injection) lands in the session log.
				// The browser's SessionManager.handleSessionActivity
				// (web-frontend .../sessions/manager.ts) updates the
				// sidebar row's "last activity" timestamp and re-orders
				// the session list by recency; without this bridge the
				// timestamps stay frozen until the next reconnect.
				//
				// Wire: {type:"emit", event:"api-session/activity",
				//        args:[sessionId:str, time:int(ms)]}.
				//
				// Why both filters: event.type === 'user/message' alone
				// is too loose — every tool result and plugin injection
				// also produces user/message-shaped events. The
				// source.kind === 'user' filter is what distinguishes
				// user-typed text from system-injected messages (dsh
				// parity; see llm/llm/types.go:208-215 for Source*
				// constants).
				//
				// We re-use the same session/event subscription that
				// handles typed host-frame broadcast (no separate listener
				// needed) — the dsh equivalent also collapses these into
				// one listener body.
				if p.Event.Type == "user/message" {
					if data, ok := p.Event.Data.(map[string]any); ok {
						if src, ok := data["source"].(map[string]any); ok {
							if kind, _ := src["kind"].(string); kind == "user" {
								gateway.GlobalEventForwarder().PublishEmit(
									"api-session/activity",
									[]any{p.SessionID, p.Event.Time},
								)
							}
						}
					}
				}
			}); err != nil {
				return fmt.Errorf("session-controller: subscribe session/event bridge: %w", err)
			}

			// Bridge agent/status → api-session/status emit frame
			// (dsh packages/api/session-controller/src/index.ts:142-144
			// + RemoteEventEmitFrame from
			// packages/api/gateway/src/index.ts:447-454).
			//
			// The browser's SessionManager.handleSessionStatus walks
			// both the session-list row AND every loaded/in-flight
			// subagent catalog child row (web-frontend .../sessions/
			// manager.ts:760-764 + 814-831), so a single wire shape
			// fixes both the session-list tooltip ("空闲" → "进行中")
			// and the subagent dropdown running dot.
			//
			// Wire: {type:"emit", event:"api-session/status",
			//        args:[sessionId, running:bool]}.
			//
			// Global:true is REQUIRED — agent events emit on the
			// agent's IsolateShared("agents", id) subtree and root-level
			// listeners are filtered out by gocordis EmitScoped without
			// it. Pattern mirrors loop_test.go:205 for agent/error.
			if _, err := cordis.OnWithOptions(ctx, agent.AgentStatus,
				cordis.ListenerOptions{Global: true},
				func(p agent.StatusPayload) {
					ctx.Logger().Debug("agent/status bridge fired",
						"agentID", p.AgentID, "status", p.Status)
					// Push to the /api/remote.mux $events stream
					// (dsh api-gateway transport). GlobalEventForwarder
					// is a process-singleton published in
					// host/typert/gateway/forwarder.go and consumes
					// the per-subscriber RemoteEventQueue pattern
					// (sync.Cond-based, no silent drop).
					gateway.GlobalEventForwarder().PublishEmit(
						"api-session/status",
						[]any{p.AgentID, p.Status == "running"},
					)
				}); err != nil {
				return fmt.Errorf("session-controller: subscribe agent/status bridge: %w", err)
			}
			ctx.Logger().Info("agent/status bridge armed")

			// dsh publishAgentAvailability: agent/created and agent/disposed
			// re-publish the live summary so agentAvailable follows the
			// agent (a continuable child's view is writable only while its
			// parent's agent is available).
			publishAvailability := func(sessionID string) {
				if sess, ok := sc.sessions.Get(sessionID); ok {
					gateway.GlobalEventForwarder().PublishEmit("api-session/added", []any{sc.liveSummary(sess)})
				}
			}
			if _, err := cordis.OnWithOptions(ctx, agent.AgentCreated, cordis.ListenerOptions{Global: true},
				func(p agent.CreatedPayload) { go publishAvailability(p.SessionID) }); err != nil {
				return fmt.Errorf("session-controller: subscribe agent/created availability: %w", err)
			}
			if _, err := cordis.OnWithOptions(ctx, agent.AgentDisposed, cordis.ListenerOptions{Global: true},
				func(p agent.DisposedPayload) { go publishAvailability(p.AgentID) }); err != nil {
				return fmt.Errorf("session-controller: subscribe agent/disposed availability: %w", err)
			}

			// Bridge agent/error → api-session/error emit frame
			// (dsh packages/api/session-controller/src/index.ts:155-157).
			//
			// The browser's SessionManager.handleSessionError
			// (web-frontend .../sessions/manager.ts) flags the snapshot
			// while retaining the resident instance — used by the
			// session-list row tooltip ("失败") and the active-session
			// error banner. Without this bridge, agent turn failures
			// never reach the FE on the api-session/* transport; the
			// session just stays in "running" → "idle" via the status
			// bridge and the user sees no error indication.
			//
			// Wire: {type:"emit", event:"api-session/error",
			//        args:[sessionId, message:str]}.
			//
			// Global:true is REQUIRED — agent events emit via
			// EmitScoped(ctx, AgentError, ScopeFilter("agents"), ...) on
			// the agent's IsolateShared("agents", id) subtree; root-level
			// listeners are filtered out without it (same pattern as the
			// agent/status bridge above and core/agent-loop/loop_test.go:205).
			if _, err := cordis.OnWithOptions(ctx, agent.AgentError,
				cordis.ListenerOptions{Global: true},
				func(p agent.ErrorPayload) {
					// ErrorPayload.Err is the human-readable message
					// (failure.Message falling back to err.Error() when
					// Failure is nil — see agent.go:228-242). This is the
					// dsh "errorChain(error)" equivalent.
					msg := p.Err
					if p.Failure != nil && p.Failure.Message != "" {
						msg = p.Failure.Message
					}
					ctx.Logger().Debug("agent/error bridge fired",
						"agentID", p.AgentID, "msg", msg)
					gateway.GlobalEventForwarder().PublishEmit(
						"api-session/error",
						[]any{p.AgentID, msg},
					)
				}); err != nil {
				return fmt.Errorf("session-controller: subscribe agent/error bridge: %w", err)
			}
			ctx.Logger().Info("agent/error bridge armed")

			// Bridge session/disposed → api-session/removed emit frame
			// (dsh packages/api/session-controller/src/index.ts:149-151).
			//
			// The browser's SessionManager.handleSessionRemoved
			// (web-frontend .../sessions/manager.ts) drops the row from
			// sessions.byId and prunes it from the sidebar; without this
			// bridge the FE only learns about disposed sessions on next
			// reconnect (when session.list re-pulls), and disposed
			// subagent children linger in byId forever.
			//
			// Wire: {type:"emit", event:"api-session/removed",
			//        args:[sessionId:str]}.
			//
			// cordis.On (not OnWithOptions{Global:true}): session events
			// are emitted via plain cordis.Emit on the host root ctx
			// (session/session.go:482, 568); the listener is on the
			// same root ctx, so a plain registration reaches the
			// broadcast. Pattern mirrors the session/created and
			// session/event bridges elsewhere in this Apply.
			if _, err := cordis.On(ctx, session.SessionDisposed,
				func(p session.DisposedPayload) {
					ctx.Logger().Debug("session/disposed bridge fired",
						"sessionID", p.SessionID)
					gateway.GlobalEventForwarder().PublishEmit(
						"api-session/removed",
						[]any{p.SessionID},
					)
				}); err != nil {
				return fmt.Errorf("session-controller: subscribe session/disposed bridge: %w", err)
			}
			ctx.Logger().Info("session/disposed bridge armed")

			// Bridge agent/assistant-stream → typed host-frame
			// assistant-stream frame.
			//
			// dsh session-controller README §"Web adapter explicitly opts
			// into cursorless Assistant frames" describes the
			// session/follow wire protocol: each frame carries
			// `{type: "assistant-stream", frame: AssistantStreamFrame}`
			// (start / chunk / end; AssistantStreamFrame = union of three
			// tagged records — see packages/core/agent/src/runtime-types.ts
			// :128-161). The browser's ClientAssistantStream reducer
			// (web-frontend/packages/client/ui-chat/src/client/sessions/
			// assistant-stream.ts) folds these into transient rows the
			// Conversation assembler renders as live chunks BEFORE the
			// durable assistant/message commits. Without this bridge
			// every assistant turn is rendered all-at-once on
			// assistant/message arrival — the symptom "看不到流式输出".
			//
			// Global:true is REQUIRED — agent events emit on the agent's
			// IsolateShared("agents", id) subtree and root-level listeners
			// are filtered out without it. Pattern mirrors the
			// agent/status bridge above (which carries the same comment).
			// Bridge agent/assistant-stream → typed host-frame
			// assistant-stream frame.
			//
			// dsh session-controller README §"Web adapter explicitly opts
			// into cursorless Assistant frames" describes the
			// session/follow wire protocol: each frame carries
			// `{type: "assistant-stream", frame: AssistantStreamFrame}`
			// (start / chunk / end; AssistantStreamFrame = union of three
			// tagged records — see packages/core/agent/src/runtime-types.ts
			// :128-161). The browser's ClientAssistantStream reducer
			// (web-frontend/packages/client/ui-chat/src/client/sessions/
			// assistant-stream.ts) folds these into transient rows the
			// Conversation assembler renders as live chunks BEFORE the
			// durable assistant/message commits. Without this bridge
			// every assistant turn is rendered all-at-once on
			// assistant/message arrival — the symptom "看不到流式输出".
			//
			// cordis.On (not OnWithOptions{Global:true}): the agent
			// loop emits via plain cordis.Emit (not EmitScoped); the
			// listener is on the host root ctx and the agent's actx is
			// a forked subtree that shares the same tree, so a plain
			// registration reaches the broadcast. The EmitScoped /
			// Global:true pattern used by other agent events did not
			// deliver to this listener in a 2026-09-13 debug session —
			// pattern matches session.SessionEvent instead, which the
			// session/event bridge in this same Apply already uses.
			if _, err := cordis.On(ctx, agent.AssistantStreamEvent,
				func(p agent.AssistantStreamPayload) {
					// PublishHostFrame writes a raw JSON object to every
					// subscriber of the frame channel. The session/follow
					// handler (stream.go:295-339) dispatches on
					// frame["type"]: 'event' is filtered through nextSeq
					// (per-session gate); 'assistant-stream' is forwarded
					// verbatim to the WS client so the browser's
					// ClientAssistantStream reducer can fold the live
					// chunks into transient rows. Projection / jobs /
					// unknown types are dropped at the Host (they would
					// crash the FE journal which expects every entry to
					// be SessionHistoryRecord-shaped).
					gateway.PublishHostFrame(map[string]any{
						"type":      "assistant-stream",
						"sessionId": p.SessionID, // host routing only; stripped before the wire
						"frame":     p.Frame,
					})
				}); err != nil {
				return fmt.Errorf("session-controller: subscribe agent/assistant-stream bridge: %w", err)
			}
			ctx.Logger().Info("agent/assistant-stream bridge armed")

			// Bridge session/created → api-session/added for ALL session
			// creations, not just RPC-driven parent sessions (dsh
			// packages/api/session-controller/src/index.ts:146-148).
			//
			// Why this exists: subagent children are created in-process
			// (subagent/continuation.go:600 registry.CreateWith →
			// agent/agent.go:582 store.PrepareWithSeed) and never go
			// through the session.create RPC. Without this bridge the
			// child never reaches the FE's sessions.byId — the chevron
			// stays hidden until the user navigates away and back, when
			// refreshSubagents re-pulls the catalog via subagents/list.
			// The child header carries origin='subagent' +
			// parentSessionId, so handleSessionAdded.markCatalogParentExpandable
			// (web-frontend .../sessions/manager.ts:719-720) lights up
			// the chevron immediately. The explicit call in
			// handleSessionCreate (methods.go:842) is removed — this
			// subscription is the single source of truth, matching dsh
			// (which subscribes once at module load and never re-emits
			// from the RPC handler).
			//
			// Wire: {type:"emit", event:"api-session/added",
			//        args:[SessionSummary]} (see projections.go:434-497).
			//
			// Subagent start may also fire before the session-controller
			// subscribes if a stale child is restored from persistence —
			// that's fine, the bridge only misses events that happen
			// during Apply, and the FE catches up via the next
			// session.list refresh.
			if _, err := cordis.On(ctx, session.SessionCreated,
				func(p session.CreatedPayload) {
					sc.publishSessionAdded(p.Session)
				}); err != nil {
				return fmt.Errorf("session-controller: subscribe session/created bridge: %w", err)
			}
			ctx.Logger().Info("session/created bridge armed")

			if _, err := ctx.Provide(ServiceName, sc, nil); err != nil {
				return err
			}
			return nil
		},
	}
}

// newController builds a Controller by reading required services from the
// cordis context. Optional services (llm, permission, approval) read with
// GetAs — absent ones degrade the corresponding feature, not the plugin.
func newController(ctx *cordis.Context) (*Controller, error) {
	g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
	if !ok {
		return nil, errMissing("typertGateway")
	}
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return nil, errMissing("sessions")
	}
	ws, ok := cordis.GetAs[*httpserver.Server](ctx, "webServer")
	if !ok {
		return nil, errMissing("webServer")
	}
	projections, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		return nil, errMissing("sessionProjections")
	}
	var pst *persistence.Store
	if p, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence"); ok {
		pst = p
	}
	var reg *agent.AgentRegistry
	if r, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents"); ok {
		reg = r
	}
	var llmrt *llm.LlmRuntime
	if l, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm"); ok {
		llmrt = l
	}
	var perms *presets.Service
	if p, ok := cordis.GetAs[*presets.Service](ctx, "permission"); ok {
		perms = p
	}
	var wb gateway.WorkspaceBackend
	if b, ok := cordis.GetAs[gateway.WorkspaceBackend](ctx, gateway.ServiceNameWorkspaceBackend); ok {
		wb = b
	}
	var cmds *commands.Runtime
	if c, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName); ok {
		cmds = c
	}
	var aps *agentpresets.Service
	if v, ok := cordis.GetAs[*agentpresets.Service](ctx, agentpresets.ServiceName); ok {
		aps = v
	}
	var defaultModel *agentdefaultmodel.Service
	if d, ok := cordis.GetAs[*agentdefaultmodel.Service](ctx, agentdefaultmodel.ServiceName); ok {
		defaultModel = d
	}
	var creds credentials.Provider
	if p, ok := ctx.Get("credentials"); ok {
		if cp, ok := p.(credentials.Provider); ok {
			creds = cp
		}
	}
	var skills *skill.Registry
	if r, ok := cordis.GetAs[*skill.Registry](ctx, skill.ServiceName); ok {
		skills = r
	}
	return &Controller{
		ctx:          ctx,
		followLogger: ctx.Logger(),
		gateway:      g,
		sessions:     store,
		persistence:  pst,
		projections:  projections,
		agents:       reg,
		llmrt:        llmrt,
		defaultModel: defaultModel,
		permissions:  perms,
		workspaces:   wb,
		webserver:    ws,
		commands:     cmds,
		credentials:  creds,
		skills:       skills,
		agentPresets: aps,
	}, nil
}

// errMissing formats a single-line missing-service error for Apply().
func errMissing(name string) error {
	return &missingServiceErr{name: name}
}

type missingServiceErr struct{ name string }

func (e *missingServiceErr) Error() string {
	return "session-controller: required cordis service not found: " + e.name
}
