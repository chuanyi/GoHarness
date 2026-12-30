package workspacecontroller

// workspace-state management (load / persist / find / attach / push frames).
// Was in host/apiproxy/workspaces.go.

import (
	"encoding/json"
	"sync"
	"time"

	gateway "go-harness/host/typert/gateway"
)

func nowISO() string { return time.Now().UTC().Format(time.RFC3339) }

// workspaceView renders one WorkspaceView (dsh wire shape).
func workspaceView(w *workspaceRecord) map[string]any {
	sessions := w.SessionIDs
	if sessions == nil {
		sessions = []string{}
	}
	return map[string]any{
		"workspaceId": w.ID, "path": w.Path, "title": w.Title,
		"sessionIds": sessions, "createdAt": w.CreatedAt, "updatedAt": w.UpdatedAt,
	}
}

// workspaceBaselineItems returns the current workspace list as
// []WorkspaceView (dsh workspaceBaseline.items). Honors wsState.Order.
func (c *Controller) workspaceBaselineItems() []map[string]any {
	items := make([]map[string]any, 0, len(c.wsState.Order))
	for _, id := range c.wsState.Order {
		if w, ok := c.workspaces[id]; ok {
			items = append(items, workspaceView(w))
		}
	}
	return items
}

// loadWorkspaces reads the registry from storage (once).
func (c *Controller) loadWorkspaces() {
	if c.workspacesLoaded {
		return
	}
	c.workspacesLoaded = true
	if c.domain == nil {
		return
	}
	v, ok := c.domain.Get(WireStateKey)
	if !ok {
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	var state struct {
		Items    []*workspaceRecord `json:"items"`
		Order    []string           `json:"order"`
		Archived []string           `json:"archivedSessionIds"`
		Pinned   []string           `json:"pinnedSessionIds"`
		Default  string             `json:"defaultWorkspaceId"`
	}
	if json.Unmarshal(raw, &state) != nil {
		return
	}
	for _, w := range state.Items {
		c.workspaces[w.ID] = w
	}
	c.wsState.Order = state.Order
	c.wsState.Archived = state.Archived
	c.wsState.Pinned = state.Pinned
	c.wsState.DefaultID = state.Default
}

// persistWorkspaces writes the registry back to storage.
func (c *Controller) persistWorkspaces() {
	if c.domain == nil {
		return
	}
	items := make([]*workspaceRecord, 0, len(c.wsState.Order))
	for _, id := range c.wsState.Order {
		if w, ok := c.workspaces[id]; ok {
			items = append(items, w)
		}
	}
	_ = c.domain.Set(WireStateKey, map[string]any{
		"items":              items,
		"order":              c.wsState.Order,
		"archivedSessionIds": c.wsState.Archived,
		"pinnedSessionIds":   c.pinned(),
		"defaultWorkspaceId": c.wsState.DefaultID,
	})
}

// findWorkspaceByPath returns an existing workspace adopting a path.
func (c *Controller) findWorkspaceByPath(path string) *workspaceRecord {
	for _, w := range c.workspaces {
		if w.Path == path {
			return w
		}
	}
	return nil
}

// attachSessionToWorkspace records a session in its workspace.
func (c *Controller) attachSessionToWorkspace(workspaceID, sessionID string) {
	for _, w := range c.workspaces {
		if w.ID != workspaceID {
			continue
		}
		for _, s := range w.SessionIDs {
			if s == sessionID {
				return
			}
		}
		w.SessionIDs = append(w.SessionIDs, sessionID)
		w.UpdatedAt = nowISO()
		c.persistWorkspaces()
		c.pushWorkspaceChanged(w)
		return
	}
}

// isArchived reports whether id is in the archived list.
func (c *Controller) isArchived(id string) bool {
	for _, s := range c.wsState.Archived {
		if s == id {
			return true
		}
	}
	return false
}

// pushWorkspaceChanged broadcasts the durable full-snapshot frame.
func (c *Controller) pushWorkspaceChanged(w *workspaceRecord) {
	gateway.PublishHostFrame(map[string]any{"type": "host/workspace-changed", "workspace": workspaceView(w)})
}

func (c *Controller) pushOrderChanged() {
	gateway.PublishHostFrame(map[string]any{"type": "host/workspace-order-changed", "workspaceIds": c.wsState.Order})
}

// pinned returns the pin set as a non-nil slice (the client reads
// pinnedSessionIds.length; a nil slice would marshal as null).
func (c *Controller) pinned() []string {
	if c.wsState.Pinned == nil {
		return []string{}
	}
	return c.wsState.Pinned
}

func (c *Controller) pushPinnedChanged() {
	gateway.PublishHostFrame(map[string]any{"type": "host/pinned-sessions-changed", "pinnedSessionIds": c.pinned()})
}

func (c *Controller) pushArchivedChanged() {
	gateway.PublishHostFrame(map[string]any{"type": "host/archived-sessions-changed", "archivedSessionIds": c.wsState.Archived})
}

// re-export sync.Mutex placeholder; the actual mutex lives on Controller.
var _ sync.Mutex
