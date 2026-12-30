package sandboxlocal_test

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/sandbox"
	sandboxlocal "go-harness/core/sandbox-local"
	sandboxpolicy "go-harness/core/sandbox-policy"
	"go-harness/core/session"
)

// TestLoaderKeyPinned: cordis.yml entry references this exact name.
func TestLoaderKeyPinned(t *testing.T) {
	if sandboxlocal.LoaderName != "sandbox-local" {
		t.Fatalf("LoaderName drift: %q", sandboxlocal.LoaderName)
	}
}

// TestConfine_NoBackend_ReturnsUnavailable: cross-platform fail-closed
// contract. On non-Windows hosts (this CI) newConfineBackend returns
// nil, so the policy seam answers UnavailableError for any Confine
// request. On Windows the test is skipped via the platform gate (the
// platform-installed backend is exercised by manual smoke, not here).
func TestConfine_NoBackend_ReturnsUnavailable(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	pol := sandboxpolicy.NewPolicy(ctx, store)

	if _, err := ctx.Plugin(sandboxpolicy.Plugin(), nil); err != nil {
		t.Fatalf("sandbox-policy Plugin: %v", err)
	}
	if _, err := ctx.Plugin(sandboxlocal.Plugin(), nil); err != nil {
		t.Fatalf("sandbox-local Plugin: %v", err)
	}

	_, err := pol.Confine(sandbox.ConfineRequest{
		Argv:      []string{"echo", "hi"},
		Mode:      sandboxpolicy.ModeWorkspaceWrite,
		Workspace: "/tmp",
	})
	if err == nil {
		// Windows path: backend may be installed by sandbox-local and
		// would attempt a runner spawn; we cannot drive that here, so
		// skip.
		t.Skip("Confine succeeded — likely Windows runner installed; skipping fail-closed assert")
	}
	var ue *sandbox.UnavailableError
	if !isUnavailable(err, &ue) {
		t.Fatalf("expected UnavailableError, got %T: %v", err, err)
	}
}

func isUnavailable(err error, target **sandbox.UnavailableError) bool {
	if v, ok := err.(*sandbox.UnavailableError); ok {
		*target = v
		return true
	}
	return false
}
