// workspace-controller: dsh @deepseek-ai/dsh-api-workspace-controller +
// dsh @deepseek-ai/dsh-host-workspace registry owner.
//
// Step 6 scope: relocate host/apiproxy/workspaces.go (state + RPC methods)
// and gateway_hub.go's serveWorkspaceFollow into this controller. This
// controller OWNS the workspace state (workspaces map, wsState order/
// archived lists) — Step 5's apiproxy.WorkspaceBackend accessor
// implementations are replaced by this package's own state.
package workspacecontroller

import (
	"fmt"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/storage"
	gateway "go-harness/host/typert/gateway"
	"go-harness/infra/httpserver"
)

// ServiceName + WireStateKey are declared in doc.go.

// workspaceRecord is one durable workspace.
type workspaceRecord struct {
	ID         string   `json:"workspaceId"`
	Path       string   `json:"path"`
	Title      string   `json:"title"`
	SessionIDs []string `json:"sessionIds"`
	CreatedAt  string   `json:"createdAt"`
	UpdatedAt  string   `json:"updatedAt"`
}

// workspaceState is the durable registry state.
type workspaceState struct {
	Order    []string `json:"order"`
	Archived []string `json:"archivedSessionIds"`
	// Pinned is the registry-global pin set, most recently pinned first
	// (dsh 0.1.7 workspace pinnedSessionIds).
	Pinned []string `json:"pinnedSessionIds"`
	// DefaultID is the workspace initializeDefault created (dsh
	// defaultWorkspaceId); empty until then.
	DefaultID string `json:"defaultWorkspaceId,omitempty"`
}

// Controller owns workspace state and registers workspace.* RPC methods
// + the workspace/follow stream handler.
type Controller struct {
	ctx       *cordis.Context
	gateway   *gateway.Gateway
	webserver *httpserver.Server
	domain    *storage.Domain

	mu               sync.Mutex
	workspaces       map[string]*workspaceRecord
	wsState          workspaceState
	workspacesLoaded bool
}

// workspaceBackend is the public surface session-controller (Step 5)
// reads via the WorkspaceBackend interface.
type workspaceBackend struct{ c *Controller }

func init() { loader.Register("workspace-controller", Plugin()) }

// Plugin builds the controller; reads storage domain from ctx.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "workspace-controller",
		Inject: []string{"typertGateway", "storage"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return missingErr("typertGateway")
			}
			c := &Controller{
				ctx:        ctx,
				gateway:    g,
				workspaces: map[string]*workspaceRecord{},
				wsState:    workspaceState{Order: []string{}, Archived: []string{}},
			}
			if ws, ok := cordis.GetAs[*httpserver.Server](ctx, "webServer"); ok {
				c.webserver = ws
			}
			if st, ok := cordis.GetAs[*storage.Store](ctx, "storage"); ok {
				if d, err := st.Domain(WireStateKey); err == nil {
					c.domain = d
				}
			}
			c.registerMethods()
			c.registerStream()
			c.installArchivedSessionGate()
			// Replace apiproxy's "workspaceBackend" provider (Step 5 shim).
			if _, ok := cordis.GetAs[gateway.WorkspaceBackend](ctx, gateway.ServiceNameWorkspaceBackend); !ok {
				_, _ = ctx.Provide(gateway.ServiceNameWorkspaceBackend, &workspaceBackend{c: c}, nil)
			}
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

// WorkspaceBackend interface methods (Step 6 replaces apiproxy's).

func (b *workspaceBackend) WorkspacePath(id string) (string, bool) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	w, ok := b.c.workspaces[id]
	if !ok {
		return "", false
	}
	return w.Path, true
}

func (b *workspaceBackend) AttachSession(workspaceID, sessionID string) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	b.c.attachSessionToWorkspace(workspaceID, sessionID)
}

func (b *workspaceBackend) WorkspaceOfPath(cwd string) (id string, path string, ok bool) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	if w := b.c.findWorkspaceByPath(cwd); w != nil {
		return w.ID, w.Path, true
	}
	return "", "", false
}

func (b *workspaceBackend) WorkspaceOfSession(sessionID string) (string, bool) {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	for id, w := range b.c.workspaces {
		for _, s := range w.SessionIDs {
			if s == sessionID {
				return id, true
			}
		}
	}
	return "", false
}

func (b *workspaceBackend) IsArchived(id string) bool {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	return b.c.isArchived(id)
}

func (b *workspaceBackend) LoadWorkspaces() {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	b.c.loadWorkspaces()
}

// expose to state.go + methods.go + stream.go via the package-level
// (state.go defines the methods; methods.go / stream.go bind the wire).

func missingErr(name string) error {
	return fmt.Errorf("workspace-controller: required cordis service missing: %s", name)
}
