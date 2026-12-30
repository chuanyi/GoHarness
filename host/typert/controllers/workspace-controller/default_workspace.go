package workspacecontroller

import (
	"gocordis/cordis"

	"go-harness/core/session"
)

// defaultWorkspaceDirectory is the first-run workspace's directory name and
// title (dsh DEFAULT_WORKSPACE_DIRECTORY; the client shows a localized
// title for it).
const defaultWorkspaceDirectory = "default-workspace"

// archived returns the archived list as a non-nil slice (a nil slice would
// marshal as null on the wire).
func (c *Controller) archived() []string {
	if c.wsState.Archived == nil {
		return []string{}
	}
	return c.wsState.Archived
}

// anySession reports whether any session exists, live or persisted —
// initializeDefault only acts on a fresh install. Both stores are optional
// compositions looked up at call time.
func (c *Controller) anySession() bool {
	if st, ok := cordis.GetAs[*session.Store](c.ctx, "sessions"); ok && len(st.List()) > 0 {
		return true
	}
	if p, ok := c.ctx.Get("sessionPersistence"); ok {
		if lister, ok := p.(interface{ IDs() ([]string, error) }); ok {
			if ids, err := lister.IDs(); err == nil && len(ids) > 0 {
				return true
			}
		}
	}
	return false
}

// documentsDirectory is swapped by tests so they never touch the real
// Documents folder.
var documentsDirectory = platformDocumentsDirectory
