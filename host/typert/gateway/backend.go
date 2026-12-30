// typert-gateway backend: a small interface that controllers consume to
// reach workspace-controller-owned state (Step 5 stub, Step 6 real).
//
// session-controller needs to look up workspace records and attach sessions
// to them during session.create / session.prompt. workspace-controller
// (Step 6) owns that state. Before workspace-controller lands, apiproxy's
// legacy Gateway exposes the same surface via plain methods; the gateway's
// Plugin() provides "workspaceBackend" service = itself (structural typing).
//
// Step 6 will swap the provider: workspace-controller.Plugin() will
// Provide("workspaceBackend", wsCtrl, ...) and session-controller will
// read it via cordis.GetAs without further changes.
package typertgateway

// WorkspaceBackend is the workspace-state interface session-controller
// reads through.
//
// Step 5 implementation: apiproxy's legacy Gateway (see add-on methods in
// host/apiproxy/workspaces.go).
//
// Step 6 implementation: workspace-controller (host/typert/controllers/
// workspace-controller) — replaces apiproxy's provider.
type WorkspaceBackend interface {
	// WorkspacePath returns the absolute path of the workspace with the
	// given id, if registered.
	WorkspacePath(id string) (string, bool)
	// AttachSession marks sessionID as belonging to workspaceID (the
	// workspace's sessionIds list gets updated; persisted on next
	// checkpoint).
	AttachSession(workspaceID, sessionID string)
	// WorkspaceOfPath finds the workspace whose path is cwd (after path
	// canonicalization). Returns id, path, ok.
	WorkspaceOfPath(cwd string) (id string, path string, ok bool)
	// WorkspaceOfSession finds the workspace whose sessionIds list the
	// session (dsh forkWorkspace direct membership).
	WorkspaceOfSession(sessionID string) (id string, ok bool)
	// IsArchived reports whether id is in the archived list.
	IsArchived(id string) bool
	// LoadWorkspaces ensures the workspace registry is materialized from
	// storage (idempotent; the apiproxy impl gates on workspacesLoaded).
	LoadWorkspaces()
}

// ServiceNameWorkspaceBackend is the cordis service name used to look up
// a WorkspaceBackend.
const ServiceNameWorkspaceBackend = "workspaceBackend"
