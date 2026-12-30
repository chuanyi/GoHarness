package workspacefilescontroller

import (
	"context"
	"encoding/json"

	"gocordis/cordis"

	"go-harness/core/fs"
	gateway "go-harness/host/typert/gateway"
)

// wfChangesReq: dsh 0.1.7 workspaceFiles.changes(scope, path) — one watched
// target (a file or a directory inside the workspace).
type wfChangesReq struct {
	WorkspaceFileScopeID string `json:"workspaceFileScopeId"`
	Path                 string `json:"path"`
}

// serveChanges follows one path (dsh WorkspaceChangeFeed.follow): a `ready`
// frame once the target resolves, then a `change` frame for the watched
// target itself — its current version, or absent — whenever it (a file) or
// anything under it (a directory) is observed changing. A directory outside
// the workspace is workspace-file/outside-workspace. The stream item is the
// bare WorkspaceFileWatchFrame; the gateway adds the item envelope.
//
// Observations come from the fs/observed seam (writes made through the
// harness fs service), not an OS watcher.
func (c *Controller) serveChanges(payload json.RawMessage, abort <-chan struct{}, write func(any) error) *gateway.RpcError {
	var req wfChangesReq
	if err := gateway.DecodeEnvelope(payload, &req); err != nil {
		return rpcErrBadRequest("invalid workspaceFiles.changes arguments")
	}
	if req.Path == "" {
		req.Path = "."
	}
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return rpcErr
	}
	abs, target, local, rpcErr := c.resolveAbs(root, req.Path)
	if rpcErr != nil {
		return rpcErr
	}
	stat := func() (fs.FsPathInfo, bool) {
		info, err := local.Stat(context.Background(), abs)
		return info, err == nil
	}
	info, exists := stat()
	isDir := exists && info.Info.Kind == fs.KindDirectory
	if isDir && !c.containsRoot(root, target) {
		return rpcErrOutsideWorkspace(req.Path)
	}

	// Subscribe before `ready` so no observation after it is missed.
	ch := make(chan fs.FsTarget, 64)
	dispose, err := cordis.On(c.ctx, fs.Observed, func(payload fs.ObservedPayload) {
		select {
		case ch <- payload.Target:
		default:
			// Drop on backpressure rather than block the emit goroutine;
			// the next observation re-stats the target anyway.
		}
	})
	if err != nil {
		return gateway.RpcErr("gateway/internal", "fs/observed listener mount failed: "+err.Error(), nil)
	}
	defer dispose()

	if err := write(WorkspaceFileWatchFrame{Kind: "ready"}); err != nil {
		return nil
	}
	for {
		select {
		case <-abort:
			return nil
		case observed := <-ch:
			if observed.TargetKey != target.TargetKey {
				if !isDir {
					continue
				}
				if inside, _ := c.fs.Contains(target, observed); !inside {
					continue
				}
			}
			change := WorkspaceFileChange{AbsolutePath: target.TargetKey}
			if info, ok := stat(); ok {
				change.Version = info.Info.Version
			} else {
				absent := true
				change.Absent = &absent
			}
			if err := write(WorkspaceFileWatchFrame{Kind: "change", Change: &change}); err != nil {
				return nil
			}
		}
	}
}
