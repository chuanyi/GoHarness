//go:build !windows

package sandboxlocal

import "go-harness/core/sandbox"

// newConfineBackend on non-Windows hosts: no local backend yet (dsh uses
// bwrap/Landlock on Linux, sandbox-exec on macOS — not ported). The seam
// answers SANDBOX_UNAVAILABLE fail-closed.
func newConfineBackend() sandbox.ConfineBackend { return nil }
