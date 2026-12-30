// v0.1.5-rc.2 RPC stubs added to close the wire-shape gap for the
// session-controller namespace. Each handler is a deliberate stub
// (returning dsh-shaped payloads) — full behavior lands as the
// underlying plugins (session-query-sqlite, subagent-inprocess live
// fork, host opener) get their Phase 2/3 ports.
//
// All handlers MUST keep their return shape aligned with the dsh
// @Remote declaration in deepseek-harness/packages/api/session-controller/
// src/index.ts, otherwise the front-end will silently roll the value
// back on schema mismatch (CLAUDE.md §6).

package sessioncontroller

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/session-query-sqlite"
	"go-harness/llm/llm"
	"go-harness/util/crypto"

	gateway "go-harness/host/typert/gateway"
)

// handleSessionSearch — dsh session.search (v0.1.5-rc.2).
//
// Upgraded in 2026-09-22: runs the SQLite FTS5 backend via
// ctx.sessionQuerySqlite when present. Falls back to the empty envelope
// when the engine is missing. Wire shape unchanged:
// SessionSearchValue { items, providers, workBudgetExceeded? }.
func (sc *Controller) handleSessionSearch(_ *cordis.Context, req sessionSearchReq) (any, *gateway.RpcError) {
	if req.Query == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.search query must not be empty", nil)
	}
	engine, ok := cordis.GetAs[*sessionquerysqlite.Engine](sc.ctx, "sessionQuerySqlite")
	if !ok {
		// No SQLite backend mounted — return a degraded empty envelope
		// (preserves the v0.1.5-rc.2 stub behavior so the front-end
		// shows "no matches" rather than "content search unavailable").
		return map[string]any{
			"items":     []any{},
			"providers": []any{},
			"hasMore":   false,
		}, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	page, err := engine.SearchSessions(sc.ctx.Std(), sessionquerysqlite.SessionSearchRequest{
		Query: req.Query,
		Limit: limit,
	})
	if err != nil {
		var sqe *sessionquerysqlite.SessionQueryError
		if errors.As(err, &sqe) {
			return nil, gateway.RpcErr(sessionQueryErrorCode(sqe), sqe.Message, nil)
		}
		return nil, gateway.RpcErr(gateway.CodeInternal, "session.search failed: "+err.Error(), nil)
	}
	// dsh SessionSearchValue: items, providers, hasMore, workBudgetExceeded?
	// FE consumes hasMore (manager.ts:475); must always emit a boolean.
	return map[string]any{
		"items":     page.Items,
		"providers": []any{},
		"hasMore":   page.NextCursor != "",
	}, nil
}

// sessionQueryErrorCode maps SESSION_QUERY_* error codes to wire codes.
func sessionQueryErrorCode(sqe *sessionquerysqlite.SessionQueryError) string {
	switch sqe.Code {
	case sessionquerysqlite.CodeSearchDisabled:
		return "session/search-disabled"
	case sessionquerysqlite.CodeInvalidQuery, sessionquerysqlite.CodeInvalidFilter, sessionquerysqlite.CodeInvalidLimit:
		return gateway.CodeBadRequest
	default:
		return gateway.CodeInternal
	}
}

// handleSessionFork — dsh session.fork (v0.1.7 commands.ts fork): create a
// new ordinary Session from an exact event prefix of the source. An explicit
// atSeq is the inclusive cut; omitted, the latest completed-turn prefix
// (standalone events after the last turn/end included). A cut inside an
// open turn gets synthetic forked closers (core/session fork.go). The child
// keeps the source's cwd, agent preset and workspace; its agent is created
// at once. Errors: session/not-found, session/fork-unavailable {sessionId}
// (no completed turn / no such event), gateway/bad-request.
//
// Returns SessionForkValue {sessionId}.
func (sc *Controller) handleSessionFork(_ *cordis.Context, req sessionForkReq) (any, *gateway.RpcError) {
	if req.SessionID == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.fork requires a non-empty sessionId", nil)
	}
	if req.AtSeq != nil && *req.AtSeq < 0 {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "atSeq must be a non-negative safe integer", nil)
	}
	source, err := sc.materialize(req.SessionID)
	if err != nil {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, fmt.Sprintf("session %q not found", req.SessionID),
			map[string]any{"sessionId": req.SessionID})
	}
	events := source.Events()
	var boundary int64
	ok := false
	if req.AtSeq != nil {
		boundary, ok = *req.AtSeq, true
	} else {
		boundary, ok = session.LatestCompletedPrefixBoundary(events)
	}
	if !ok || boundary >= int64(len(events)) || events[boundary].Seq != boundary {
		msg := fmt.Sprintf("session %q has no completed turn to fork from", req.SessionID)
		if req.AtSeq != nil {
			last := "none"
			if n := len(events); n > 0 {
				last = fmt.Sprint(events[n-1].Seq)
			}
			msg = fmt.Sprintf("event %d does not exist in session %q (last seq: %s)", *req.AtSeq, req.SessionID, last)
		}
		return nil, gateway.RpcErr("session/fork-unavailable", msg, map[string]any{"sessionId": req.SessionID})
	}
	if sc.agents == nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "session-controller: agents service missing")
	}
	header := source.Header()
	// dsh forkWorkspace: the workspace listing the source, else (for a
	// subagent source) the nearest listed ancestor.
	workspaceID := ""
	if sc.workspaces != nil {
		for id := header.ID; id != "" && workspaceID == ""; {
			if ws, found := sc.workspaces.WorkspaceOfSession(id); found {
				workspaceID = ws
				break
			}
			if header.Origin != subagentOrigin {
				break
			}
			parent, perr := sc.materialize(id)
			if perr != nil {
				break
			}
			id = parent.Header().ParentSession
		}
	}
	childID := "session-" + crypto.RandomUUID()
	provider, model := sc.defaultRouting()
	// The child is an ordinary Session seeded with the exact prefix (the
	// end-seed marker and synthetic closers are its own events); it keeps
	// the source's workspace directory and agent preset (dsh fork).
	if _, rpcErr := sc.createAgent(agent.CreateAgentOptions{
		ID:            childID,
		Provider:      provider,
		Model:         model,
		Cwd:           header.Cwd,
		ParentSession: header.ID,
		Seed:          session.BuildForkSeed(events, boundary),
		SeedLineage:   int(boundary + 1),
		AgentPreset:   header.AgentPreset,
	}); rpcErr != nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, fmt.Sprintf("failed to fork session %q: %s", req.SessionID, rpcErr.Message))
	}
	if workspaceID != "" {
		sc.workspaces.AttachSession(workspaceID, childID)
	}
	return map[string]any{"sessionId": childID}, nil
}

// handleSessionUpdateQueue — dsh session.updateQueue (v0.1.7
// commands.ts updateQueue).
//
// Mutates one still-pending queue occurrence. dsh action shapes:
//
//	{kind: "remove"}                            — drop the message
//	{kind: "edit", content: ContentBlock[]}     — rewrite text blocks
//	{kind: "steer"}                             — move a next-turn item
//	                                              into the running turn
//
// Edit content must be text only (session/attachment-invalid reason
// QUEUE_EDIT_NON_TEXT) with non-whitespace text (gateway/bad-request).
// A session that cannot be resolved has no pending item
// (session/queue-item-not-found); steering an item that is already steered
// work, or while the agent is not running, is session/steer-unavailable —
// the browser's queue row swallows both codes.
//
// Returns SessionUpdateQueueValue {accepted: true}. The inbox mutation
// fires agent/inbox/removed / edited / inserted for any listener (the FE
// retires its local echo on removed).
func (sc *Controller) handleSessionUpdateQueue(_ *cordis.Context, req sessionUpdateQueueReq) (any, *gateway.RpcError) {
	if req.SessionID == "" || req.ItemID == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.updateQueue requires sessionId and itemId", nil)
	}
	if req.Action == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.updateQueue requires non-empty action JSON", nil)
	}

	var action struct {
		Kind     string             `json:"kind"`
		Provider string             `json:"provider"`
		Model    string             `json:"model"`
		Content  []llm.ContentBlock `json:"content,omitempty"`
	}
	if err := json.Unmarshal([]byte(req.Action), &action); err != nil {
		return nil, gateway.RpcErr(gateway.CodeBadRequest,
			"session.updateQueue: action must be JSON {kind:'remove'|'edit'|'steer', content?:[...]}: "+err.Error(), nil)
	}
	switch action.Kind {
	case "remove", "steer", "retryRoute", "discardRoute", "resumeQueue":
		// no extra fields
	case "edit":
		hasText := false
		for _, b := range action.Content {
			if b.Type != llm.BlockText {
				return nil, gateway.RpcErr("session/attachment-invalid",
					"queue edits accept text content only", map[string]any{"reason": "QUEUE_EDIT_NON_TEXT"})
			}
			if strings.TrimSpace(b.Text) != "" {
				hasText = true
			}
		}
		if !hasText {
			return nil, gateway.RpcErr(gateway.CodeBadRequest,
				"queue edit content must include non-whitespace text", nil)
		}
	default:
		return nil, gateway.RpcErr(gateway.CodeBadRequest,
			"session.updateQueue: action.kind must be 'remove', 'edit' or 'steer'", nil)
	}

	notPending := gateway.RpcErr("session/queue-item-not-found",
		"queued item is no longer pending", map[string]any{"itemId": req.ItemID})
	// Get the agent: live first, then cold-restore via Resume. A session
	// that cannot be resolved holds no pending item (dsh collapses
	// session/not-found to session/queue-item-not-found).
	if sc.agents == nil {
		return nil, notPending
	}
	if action.Kind == "resumeQueue" {
		a, err := sc.ResolveAgent(req.SessionID)
		if err != nil {
			return nil, notPending
		}
		q, ok := a.(interface{ ResumePending(string) bool })
		if !ok || !q.ResumePending(req.ItemID) {
			return nil, notPending
		}
		return map[string]any{"accepted": true}, nil
	}
	if action.Kind == "retryRoute" || action.Kind == "discardRoute" {
		a, err := sc.ResolveAgent(req.SessionID)
		if err != nil {
			return nil, notPending
		}
		queue, ok := a.(interface {
			ResolveHeld(string, string, string, bool) (string, bool)
		})
		if !ok {
			return nil, notPending
		}
		retry := action.Kind == "retryRoute"
		if retry {
			ref := a.Selection()
			if ref == nil {
				return nil, notPending
			}
			live := ref.Current()
			if live.Provider != action.Provider || live.Model != action.Model {
				return nil, gateway.RpcErr("session/model-changed", "模型已变化，请重新确认", nil)
			}
			if err := sc.llmrt.CheckInteractiveModel(sc.ctx.Std(), live.Provider, live.Model, sc.defaultModel.Configured(live.Provider, live.Model)); err != nil {
				return nil, gateway.RpcErr("session/model-unavailable", err.Error(), nil)
			}
		}
		id, found := queue.ResolveHeld(req.ItemID, action.Provider, action.Model, retry)
		if !found {
			return nil, notPending
		}
		if !retry {
			sc.uploads.RetireRequest(req.SessionID, id)
		}
		return map[string]any{"accepted": true}, nil
	}
	a, ok := sc.agents.Get(req.SessionID)
	if !ok {
		restored, err := sc.agents.Resume(sc.ctx, req.SessionID)
		if err != nil {
			return nil, notPending
		}
		a = restored
	}

	switch action.Kind {
	case "remove":
		requestID := queuedPromptRequestID(a, req.ItemID)
		if !a.RemoveInboxItem(req.ItemID) {
			return nil, notPending
		}
		// The removed prompt never reaches history: retire the upload
		// receipts it held (dsh fileUploads.retirePrompt).
		sc.uploads.RetireRequest(req.SessionID, requestID)
	case "edit":
		if !a.EditInboxItem(req.ItemID, action.Content) {
			return nil, notPending
		}
	case "steer":
		steerer, ok := a.(interface {
			SteerInboxItem(id string) (found, steered bool)
		})
		if !ok {
			return nil, gateway.RpcErr("session/steer-unavailable",
				"current turn no longer accepts steering", map[string]any{"itemId": req.ItemID})
		}
		found, steered := steerer.SteerInboxItem(req.ItemID)
		if !found {
			return nil, notPending
		}
		if !steered {
			return nil, gateway.RpcErr("session/steer-unavailable",
				"current turn no longer accepts steering", map[string]any{"itemId": req.ItemID})
		}
	}
	return map[string]any{"accepted": true}, nil
}

// handleSessionOpenWorkspacePath — dsh session.openWorkspacePath
// (v0.1.5-rc.2). go-harness has no native host opener (Phase 3 host
// module not shipped); mirror dsh's graceful-degrade path and return
// `{opened: false, path}` so the front-end falls back to a textual
// display.
//
// dsh wire shape (SessionOpenWorkspacePathValue): { opened: boolean,
// path?: string }.
func (sc *Controller) handleSessionOpenWorkspacePath(_ *cordis.Context, req sessionOpenWorkspacePathReq) (any, *gateway.RpcError) {
	if req.Path == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.openWorkspacePath requires a non-empty path", nil)
	}
	return map[string]any{
		"opened": false,
		"path":   req.Path,
	}, nil
}

// handleSessionCanOpenWorkspacePath — dsh session.canOpenWorkspacePath
// (v0.1.5-rc.2). Capability probe; returns false until the host
// opener ships.
func (sc *Controller) handleSessionCanOpenWorkspacePath(_ *cordis.Context, _ sessionCanOpenWorkspacePathReq) (any, *gateway.RpcError) {
	return false, nil
}

// queuedPromptRequestID is the browser requestId of one queued user prompt
// (Source.RpcID), or "" when the item is absent or the agent cannot list
// its inbox.
func queuedPromptRequestID(a any, itemID string) string {
	lister, ok := a.(interface{ InboxSnapshot() []llm.Message })
	if !ok {
		return ""
	}
	for _, m := range lister.InboxSnapshot() {
		if m.ID == itemID && m.Source.Kind == llm.SourceUser {
			return m.Source.RpcID
		}
	}
	return ""
}
