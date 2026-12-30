// Package sandbox is the Go port of @deepseek-ai/dsh-sandbox confinement
// contract: the per-call types that policy consumers and backends agree on.
// The Policy service that drives Confine lives in `core/sandbox-policy`;
// the per-platform backends live in `core/sandbox-local`. This package
// holds nothing but the wire-shape types — no plugin, no loader entry, no
// runner — so consumers can import the contract without dragging in
// platform-specific code.
package sandbox

import "fmt"

// ConfineRequest names one spawn to confine (dsh SandboxExecutionPolicy
// subset).
type ConfineRequest struct {
	// Argv is the caller's spawn argv (element 0 = program).
	Argv []string
	// Mode is read-only or workspace-write (danger-full-access never
	// reaches the seam — the caller runs it unconfined).
	Mode string
	// Workspace is the absolute filesystem-normalized workspace root the
	// workspace-write mode grants.
	Workspace string
}

// ConfineResponse is the wrapped spawn plus the chosen backend's facts
// (dsh confine() result subset).
type ConfineResponse struct {
	// Wrapped argv replacing the caller's original.
	Wrapped []string
	// Enforcement is "full" or "partial" (dsh SandboxEnforcement; the
	// Windows ACL backend reports partial — Everyone-writable targets
	// stay writable, documented boundary).
	Enforcement string
}

// ConfineBackend is one confinement provider (dsh sandbox backend).
type ConfineBackend interface {
	// Available reports whether the backend can start on this host.
	Available() bool
	// Confine wraps one spawn (dsh ctx.sandbox.confine).
	Confine(req ConfineRequest) (ConfineResponse, error)
}

// UnavailableError is the fail-closed outcome without a usable backend
// (dsh SANDBOX_UNAVAILABLE, exact message).
type UnavailableError struct {
	Mode string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf(
		`sandbox mode %q is requested but no sandbox backend is usable on this host; refusing to run the command unconfined. Install bubblewrap or run a Landlock-enforcing kernel (Linux), ensure sandbox-exec is usable (macOS), or ensure the ACL restricted-token runner can start (Windows) — otherwise switch the consumer to danger-full-access.`,
		e.Mode)
}
