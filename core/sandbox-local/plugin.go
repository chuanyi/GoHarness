// Package sandboxlocal is the Go port of @deepseek-ai/dsh-sandbox-local:
// the per-platform confinement backend selection. Today the only
// implemented backend is Windows ACL (restricted-token runner); Linux
// bwrap/Landlock and macOS sandbox-exec remain a Phase 2d deferred work
// (dsh feature notes 2026-07-06).
//
// Plugin contract: at Apply, fetch the sandboxPolicy service (mounted by
// sandbox-policy earlier in the loader order) and install the local
// ConfineBackend on it via SetConfineBackend. On hosts without a usable
// backend (all non-Windows today), the seam remains fail-closed: callers
// see sandbox.UnavailableError when they try to Confine.
package sandboxlocal

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox-policy"
)

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "sandbox-local"

// Plugin installs the per-platform ConfineBackend on the sandbox-policy
// service. The sandbox-policy plugin must mount first (cordis.yml
// preserves this order: sandbox-policy then sandbox-local).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{"sandboxPolicy"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	policy, ok := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy")
	if !ok {
		return fmt.Errorf("sandbox-local: sandboxPolicy service missing (cordis.yml must list sandbox-policy before sandbox-local)")
	}
	if b := newConfineBackend(); b != nil {
		policy.SetConfineBackend(b)
	}
	return nil
}

func init() { loader.Register(LoaderName, Plugin()) }
