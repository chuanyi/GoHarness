package workspacecontroller

// workspace.* unary methods (dsh api/workspace.schema.ts). Was in
// host/apiproxy/workspaces.go (registerWorkspaceMethods).

import (
	"fmt"
	"os"
	"path/filepath"

	"gocordis/cordis"

	gateway "go-harness/host/typert/gateway"
)

// Typed request structs (gateway.RegisterTyped[T] consumers).
// DecodeEnvelope tries {args:{request:{...}}} first, then top-level —
// both shapes must satisfy the same struct, so json tags stay aligned
// with the dsh zod schema.
type workspaceListReq struct{}

type workspaceCreateReq struct {
	Path string `json:"path"`
}

type workspaceRenameReq struct {
	WorkspaceID string `json:"workspaceId"`
	Title       string `json:"title"`
}

type workspaceDeleteReq struct {
	WorkspaceID string `json:"workspaceId"`
}

type workspaceInsertBeforeReq struct {
	WorkspaceID       string `json:"workspaceId"`
	BeforeWorkspaceID string `json:"beforeWorkspaceId"`
}

type workspaceInsertSessionBeforeReq struct {
	WorkspaceID     string `json:"workspaceId"`
	SessionID       string `json:"sessionId"`
	BeforeSessionID string `json:"beforeSessionId"`
}

type workspaceArchiveSessionReq struct {
	SessionID string `json:"sessionId"`
	// StopActivity stops the Session's running work instead of refusing
	// the archive because of it (dsh 0.1.7).
	StopActivity bool `json:"stopActivity"`
}

type workspaceUnarchiveSessionReq struct {
	SessionID string `json:"sessionId"`
}

type workspaceInitializeDefaultReq struct{}

type workspacePinSessionReq struct {
	SessionID string `json:"sessionId"`
}

type workspaceUnpinSessionReq struct {
	SessionID string `json:"sessionId"`
}

// registerMethods binds workspace.* RPC handlers.
// Phase 3 #4: all 7 handlers now go through gateway.RegisterTyped[T],
// which auto-decodes the {args:{request:{...}}} envelope + top-level
// fallback (mirroring the Phase 3 #1-3 migrations).
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[workspaceListReq](g, "workspace.list", c.handleList)
	gateway.RegisterTyped[workspaceCreateReq](g, "workspace.create", c.handleCreate)
	gateway.RegisterTyped[workspaceRenameReq](g, "workspace.rename", c.handleRename)
	gateway.RegisterTyped[workspaceDeleteReq](g, "workspace.delete", c.handleDelete)
	gateway.RegisterTyped[workspaceInsertBeforeReq](g, "workspace.insertBefore", c.handleInsertBefore)
	gateway.RegisterTyped[workspaceInsertSessionBeforeReq](g, "workspace.insertSessionBefore", c.handleInsertSessionBefore)
	gateway.RegisterTyped[workspaceArchiveSessionReq](g, "workspace.archiveSession", c.handleArchiveSession)
	gateway.RegisterTyped[workspaceUnarchiveSessionReq](g, "workspace.unarchiveSession", c.handleUnarchiveSession)
	gateway.RegisterTyped[workspaceInitializeDefaultReq](g, "workspace.initializeDefault", c.handleInitializeDefault)
	gateway.RegisterTyped[workspacePinSessionReq](g, "workspace.pinSession", c.handlePinSession)
	gateway.RegisterTyped[workspaceUnpinSessionReq](g, "workspace.unpinSession", c.handleUnpinSession)
}

// handleList returns the durable workspace list.
func (c *Controller) handleList(_ *cordis.Context, _ workspaceListReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadWorkspaces()
	items := make([]map[string]any, 0, len(c.wsState.Order))
	for _, id := range c.wsState.Order {
		if w, ok := c.workspaces[id]; ok {
			items = append(items, workspaceView(w))
		}
	}
	return map[string]any{"items": items, "archivedSessionIds": c.wsState.Archived, "pinnedSessionIds": c.pinned()}, nil
}

// handleCreate creates or returns the existing workspace at path.
func (c *Controller) handleCreate(_ *cordis.Context, req workspaceCreateReq) (any, *gateway.RpcError) {
	if req.Path == "" {
		return nil, &gateway.RpcError{Code: gateway.CodeBadRequest, Message: "workspace.create: path required"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadWorkspaces()
	if existing := c.findWorkspaceByPath(req.Path); existing != nil {
		return map[string]any{"workspace": workspaceView(existing), "created": false}, nil
	}
	abs, err := filepath.Abs(req.Path)
	if err != nil {
		abs = req.Path
	}
	w := c.createWorkspaceLocked(abs, filepath.Base(abs))
	return map[string]any{"workspace": workspaceView(w), "created": true}, nil
}

// createWorkspaceLocked registers a workspace for an absolute path and
// broadcasts it. Ids are never reused: counting the current order alone
// re-minted a surviving workspace's id after a delete and overwrote it.
func (c *Controller) createWorkspaceLocked(abs, title string) *workspaceRecord {
	n := len(c.wsState.Order) + 1
	id := fmt.Sprintf("ws-%d", n)
	for c.workspaces[id] != nil {
		n++
		id = fmt.Sprintf("ws-%d", n)
	}
	now := nowISO()
	w := &workspaceRecord{
		ID: id, Path: abs, Title: title,
		SessionIDs: []string{}, CreatedAt: now, UpdatedAt: now,
	}
	c.workspaces[id] = w
	c.wsState.Order = append(c.wsState.Order, id)
	c.persistWorkspaces()
	c.pushWorkspaceChanged(w)
	c.pushOrderChanged()
	return w
}

// handleRename updates a workspace's display title.
func (c *Controller) handleRename(_ *cordis.Context, req workspaceRenameReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.workspaces[req.WorkspaceID]
	if !ok {
		return nil, gateway.RpcErr("workspace/not-found", fmt.Sprintf("workspace %q not found", req.WorkspaceID), map[string]any{"workspaceId": req.WorkspaceID})
	}
	w.Title = req.Title
	w.UpdatedAt = nowISO()
	c.persistWorkspaces()
	c.pushWorkspaceChanged(w)
	return map[string]any{"workspace": workspaceView(w)}, nil
}

// handleDelete removes a workspace.
func (c *Controller) handleDelete(_ *cordis.Context, req workspaceDeleteReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.workspaces[req.WorkspaceID]; !ok {
		return nil, gateway.RpcErr("workspace/not-found", fmt.Sprintf("workspace %q not found", req.WorkspaceID), map[string]any{"workspaceId": req.WorkspaceID})
	}
	delete(c.workspaces, req.WorkspaceID)
	for i, id := range c.wsState.Order {
		if id == req.WorkspaceID {
			c.wsState.Order = append(c.wsState.Order[:i], c.wsState.Order[i+1:]...)
			break
		}
	}
	c.persistWorkspaces()
	gateway.PublishHostFrame(map[string]any{"type": "host/workspace-removed", "workspaceId": req.WorkspaceID})
	c.pushOrderChanged()
	return map[string]any{"deleted": true}, nil
}

// handleInsertBefore moves a workspace before another in the order list.
func (c *Controller) handleInsertBefore(_ *cordis.Context, req workspaceInsertBeforeReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	order := make([]string, 0, len(c.wsState.Order))
	inserted := false
	for _, id := range c.wsState.Order {
		if id == req.WorkspaceID {
			continue
		}
		if id == req.BeforeWorkspaceID {
			order = append(order, req.WorkspaceID)
			inserted = true
		}
		order = append(order, id)
	}
	if !inserted {
		order = append(order, req.WorkspaceID)
	}
	c.wsState.Order = order
	c.persistWorkspaces()
	c.pushOrderChanged()
	return map[string]any{"workspaceIds": c.wsState.Order}, nil
}

// handleInsertSessionBefore moves a session within a workspace.
func (c *Controller) handleInsertSessionBefore(_ *cordis.Context, req workspaceInsertSessionBeforeReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.workspaces[req.WorkspaceID]
	if !ok {
		return nil, gateway.RpcErr("workspace/not-found", fmt.Sprintf("workspace %q not found", req.WorkspaceID), map[string]any{"workspaceId": req.WorkspaceID})
	}
	out := make([]string, 0, len(w.SessionIDs)+1)
	inserted := false
	for _, s := range w.SessionIDs {
		if s == req.SessionID {
			continue
		}
		if s == req.BeforeSessionID {
			out = append(out, req.SessionID)
			inserted = true
		}
		out = append(out, s)
	}
	if !inserted {
		out = append(out, req.SessionID)
	}
	w.SessionIDs = out
	w.UpdatedAt = nowISO()
	c.persistWorkspaces()
	c.pushWorkspaceChanged(w)
	return map[string]any{"workspace": workspaceView(w)}, nil
}

// handleArchiveSession moves a session to the archived list.
// Like dsh WorkspaceRegistry.archiveSession it keeps the session in its
// workspace: archiving only hides it (the 0.1.7 sidebar has an archived
// filter) and unarchiving restores it to its group. The session must be
// live or persisted (session/not-found otherwise); without stopActivity a
// session with running work is refused as workspace/session-active
// before anything is written, with stopActivity the archive is written
// first and then its work is stopped (activity.go). An already archived
// id resolves without writing, asking, or stopping.
func (c *Controller) handleArchiveSession(_ *cordis.Context, req workspaceArchiveSessionReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	for _, s := range c.wsState.Archived {
		if s == req.SessionID {
			defer c.mu.Unlock()
			return map[string]any{"archivedSessionIds": c.archived()}, nil
		}
	}
	c.mu.Unlock()
	if !c.sessionKnown(req.SessionID) {
		return nil, gateway.RpcErr("session/not-found",
			fmt.Sprintf("cannot archive session '%s': live sessions and session persistence hold no such session", req.SessionID),
			map[string]any{"sessionId": req.SessionID})
	}
	if !req.StopActivity {
		if activity := c.sessionActivityOf(req.SessionID); len(activity) > 0 {
			return nil, gateway.RpcErr("workspace/session-active", activeSessionMessage(req.SessionID, activity),
				map[string]any{"sessionId": req.SessionID, "activity": activity})
		}
	}
	c.mu.Lock()
	archived := false
	for _, s := range c.wsState.Archived {
		if s == req.SessionID {
			archived = true
		}
	}
	if !archived {
		c.wsState.Archived = append(c.wsState.Archived, req.SessionID)
	}
	// dsh archiveSession drops the session from the pin set in the same write.
	unpinned := c.removePinned(req.SessionID)
	c.persistWorkspaces()
	c.pushArchivedChanged()
	if unpinned {
		c.pushPinnedChanged()
	}
	value := map[string]any{"archivedSessionIds": c.archived()}
	c.mu.Unlock()
	if req.StopActivity && !archived {
		c.stopSessionActivity(req.SessionID)
	}
	return value, nil
}

// handleUnarchiveSession removes a session from the archived list (dsh
// unarchiveSession); a session that is not archived is a no-op.
func (c *Controller) handleUnarchiveSession(_ *cordis.Context, req workspaceUnarchiveSessionReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, s := range c.wsState.Archived {
		if s == req.SessionID {
			c.wsState.Archived = append(c.wsState.Archived[:i:i], c.wsState.Archived[i+1:]...)
			c.persistWorkspaces()
			c.pushArchivedChanged()
			break
		}
	}
	return map[string]any{"archivedSessionIds": c.archived()}, nil
}

// handleInitializeDefault creates the first-run default workspace (dsh
// workspace.initializeDefault): <Documents>/deepseek-harness/
// default-workspace, titled "default-workspace" (the client localizes that
// title). It returns the recorded default workspace when one exists, and
// no value (dsh undefined) whenever this is not a fresh install — any
// workspace, archived session, live session or persisted session.
func (c *Controller) handleInitializeDefault(_ *cordis.Context, _ workspaceInitializeDefaultReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadWorkspaces()
	if w := c.workspaces[c.wsState.DefaultID]; w != nil {
		return map[string]any{"workspace": workspaceView(w)}, nil
	}
	if len(c.wsState.Order) > 0 || len(c.wsState.Archived) > 0 || c.anySession() {
		return gateway.OmitValue, nil
	}
	docs, err := documentsDirectory()
	if err != nil {
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	path := filepath.Join(docs, "deepseek-harness", defaultWorkspaceDirectory)
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	w := c.createWorkspaceLocked(path, defaultWorkspaceDirectory)
	c.wsState.DefaultID = w.ID
	c.persistWorkspaces()
	return map[string]any{"workspace": workspaceView(w)}, nil
}

// handlePinSession prepends a session to the pin set (dsh 0.1.7
// WorkspaceRegistry.pinSession): an already pinned id is a no-op and an
// archived one is refused. Unlike dsh there is no session-existence check —
// this controller has no session index (handleArchiveSession has the same gap).
func (c *Controller) handlePinSession(_ *cordis.Context, req workspacePinSessionReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if req.SessionID == "" {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "sessionId is required")
	}
	for _, s := range c.wsState.Pinned {
		if s == req.SessionID {
			return map[string]any{"pinnedSessionIds": c.pinned()}, nil
		}
	}
	if c.isArchived(req.SessionID) {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "archived session "+req.SessionID+" cannot be pinned")
	}
	c.wsState.Pinned = append([]string{req.SessionID}, c.wsState.Pinned...)
	c.persistWorkspaces()
	c.pushPinnedChanged()
	return map[string]any{"pinnedSessionIds": c.pinned()}, nil
}

// handleUnpinSession drops a session from the pin set; idempotent, no
// existence check (dsh WorkspaceRegistry.unpinSession).
func (c *Controller) handleUnpinSession(_ *cordis.Context, req workspaceUnpinSessionReq) (any, *gateway.RpcError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.removePinned(req.SessionID) {
		c.persistWorkspaces()
		c.pushPinnedChanged()
	}
	return map[string]any{"pinnedSessionIds": c.pinned()}, nil
}

// removePinned deletes id from the pin set and reports whether it was there.
func (c *Controller) removePinned(id string) bool {
	for i, s := range c.wsState.Pinned {
		if s == id {
			c.wsState.Pinned = append(c.wsState.Pinned[:i:i], c.wsState.Pinned[i+1:]...)
			return true
		}
	}
	return false
}
