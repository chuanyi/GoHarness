package workspacefilescontroller

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/fs"
	sandboxpolicy "go-harness/core/sandbox-policy"
	"go-harness/core/session"
	sessionpersistence "go-harness/core/session-persistence"
	gateway "go-harness/host/typert/gateway"
)

// Capabilities (dsh WorkspaceFiles.config). Defaults match dsh
// src/index.ts:185-190 (2 MiB / 32 MiB / 5000 / 2000).
const (
	DefaultMaxBytes     = 2 << 20  // 2 MiB
	DefaultMaxFileBytes = 32 << 20 // 32 MiB
	DefaultMaxLines     = 5000
	DefaultMaxEntries   = 2000
)

// Controller owns the workspaceFiles.* RPC namespace plus the
// workspaceFiles/changes stream. It is a state-free façade over
// core/fs.Local: the live session store, the persistence store,
// and the sandboxPolicy deployment root are the only side-state
// it depends on.
type Controller struct {
	ctx *cordis.Context

	gateway *gateway.Gateway

	fs            *fs.Local
	sessions      *session.Store
	persistence   *sessionpersistence.Store
	sandboxPolicy *sandboxpolicy.Policy

	// capabilities (overridable from cordis.yml config)
	maxBytes     int
	maxFileBytes int
	maxLines     int
	maxEntries   int
}

func init() { loader.Register(LoaderName, Plugin()) }

// Plugin builds the controller and registers the 7 RPC methods plus
// the workspaceFiles/changes stream.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"typertGateway", "fs", "sessions", "sessionPersistence", "sandboxPolicy"},
		Apply: func(ctx *cordis.Context, config any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("workspace-files-controller: typertGateway service missing")
			}
			local, ok := cordis.GetAs[*fs.Local](ctx, "fs")
			if !ok {
				return fmt.Errorf("workspace-files-controller: fs service missing")
			}
			store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("workspace-files-controller: sessions service missing")
			}
			pst, ok := cordis.GetAs[*sessionpersistence.Store](ctx, "sessionPersistence")
			if !ok {
				return fmt.Errorf("workspace-files-controller: sessionPersistence service missing")
			}
			// sandboxPolicy is optional; without it scope resolution
			// just lacks the deployment fallback.
			var policy *sandboxpolicy.Policy
			if p, ok := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy"); ok {
				policy = p
			}
			c := &Controller{
				ctx:           ctx,
				gateway:       g,
				fs:            local,
				sessions:      store,
				persistence:   pst,
				sandboxPolicy: policy,
				maxBytes:      DefaultMaxBytes,
				maxFileBytes:  DefaultMaxFileBytes,
				maxLines:      DefaultMaxLines,
				maxEntries:    DefaultMaxEntries,
			}
			if m, ok := config.(map[string]any); ok {
				if v, ok := m["maxBytes"].(int); ok && v > 0 {
					c.maxBytes = v
				}
				if v, ok := m["maxFileBytes"].(int); ok && v > 0 {
					c.maxFileBytes = v
				}
				if v, ok := m["maxLines"].(int); ok && v > 0 {
					c.maxLines = v
				}
				if v, ok := m["maxEntries"].(int); ok && v > 0 {
					c.maxEntries = v
				}
			}
			c.registerMethods()
			c.registerStream()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

// registerMethods binds workspaceFiles.* RPC handlers.
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[wfStatReq](g, "workspaceFiles.stat", c.handleStat)
	gateway.RegisterTyped[wfReadReq](g, "workspaceFiles.read", c.handleRead)
	gateway.RegisterTyped[wfReadBytesReq](g, "workspaceFiles.readBytes", c.handleReadBytes)
	gateway.RegisterTyped[wfReadAllReq](g, "workspaceFiles.readAll", c.handleReadAll)
	gateway.RegisterTyped[wfReadRelatedReq](g, "workspaceFiles.readRelated", c.handleReadRelated)
	gateway.RegisterTyped[wfListReq](g, "workspaceFiles.list", c.handleList)
}

// registerStream installs the workspaceFiles/changes handler.
func (c *Controller) registerStream() {
	gateway.RegisterTypedStreamE[wfChangesReq](c.gateway, "workspaceFiles/changes", c.serveChanges)
}
