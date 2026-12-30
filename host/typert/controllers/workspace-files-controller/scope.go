package workspacefilescontroller

import (
	gateway "go-harness/host/typert/gateway"
)

// resolveScope returns the workspace root FsTarget for one
// workspaceFileScope (dsh scope resolution: session.header.cwd ???
// sessionPersistence.stat(sessionId).header.cwd ???
// sandboxPolicy.workspaceRoot). Returns an RPC error when no
// fallback exists; the caller turns that into a
// workspace-file/not-found reply.
func (c *Controller) resolveScope(scope WorkspaceFileScope) (string, *gateway.RpcError) {
	if scope.SessionID != "" {
		if sess, ok := c.sessions.Get(scope.SessionID); ok && sess != nil {
			if cwd := sess.Header().Cwd; cwd != "" {
				return cwd, nil
			}
		}
		if c.persistence != nil {
			if h, err := c.persistence.Stat(scope.SessionID); err == nil && h != nil {
				if h.Cwd != "" {
					return h.Cwd, nil
				}
			}
		}
	}
	if scope.WorkspaceRoot != "" {
		return scope.WorkspaceRoot, nil
	}
	if c.sandboxPolicy != nil {
		if root := c.sandboxPolicy.WorkspaceRoot(); root != "" {
			return root, nil
		}
	}
	return "", gateway.RpcErr("workspace-file/not-found", "no workspace root resolved for scope", map[string]any{"sessionId": scope.SessionID})
}
