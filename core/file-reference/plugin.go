// Package file-reference seam: Service interface + Plugin mount.
package filereference

import (
	"context"
	"errors"

	"gocordis/cordis"
	"gocordis/loader"
)

// ErrUnavailable is returned by Provider when no implementation has been
// mounted. Hosts should treat this as "feature off" rather than a hard
// error: the @-trigger source degrades to an empty list.
var ErrUnavailable = errors.New("file-reference: no Service mounted")

// Service is the workspace-file-mention backend. Hosts mount a concrete
// implementation (currently LocalService); the @-trigger source asks the
// cordis ctx for this service via Provider.
type Service interface {
	// List returns ranked candidates matching query. The frontend sends
	// query == "" for the initial @, so implementations MUST return the
	// top-N cwd-rooted entries in that case.
	List(ctx context.Context, agent AgentCtx, query string) ([]Candidate, error)
}

// holder mirrors the attachment seam pattern (core/attachment/plugin.go):
// the seam package provides a nil-Service sentinel; local stores Provide
// their own value over the slot.

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory. The seam package deliberately
// does NOT pre-Provide a nil sentinel here: doing so causes a "service
// has been registered at <seam>" collision when a concrete implementation
// (file-reference-local) later tries to Provide the real value (same
// pattern bit the attachment seam at first). Implementations are
// responsible for the Service slot; the seam only declares the Service
// interface and the wire-constant ServiceName.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(_ *cordis.Context, _ any) error {
			return nil
		},
	}
}

// Provider resolves the file-reference Service from the cordis ctx, or
// nil when no implementation is mounted. Callers should fall back to
// returning an empty list, not an error.
func Provider(ctx *cordis.Context) Service {
	v, ok := ctx.Get(ServiceName)
	if !ok {
		return nil
	}
	s, ok := v.(Service)
	if !ok {
		return nil
	}
	return s
}
