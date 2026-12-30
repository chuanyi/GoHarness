//go:build !windows

package sandboxlocal

import (
	"fmt"
	"os"
)

// RunConfine on non-Windows hosts: no ACL runner exists, so the confine
// subcommand always fails (the seam answers SANDBOX_UNAVAILABLE and never
// runs commands unconfined — dsh fail-closed contract).
func RunConfine(_ []string) int {
	fmt.Fprintln(os.Stderr, "windows-acl-run: the ACL restricted-token runner is only available on Windows")
	return 127
}
