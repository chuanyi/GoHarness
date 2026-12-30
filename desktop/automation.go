//go:build desktop_automation

package main

import (
	"os"

	_ "github.com/egoist/mygo/plugins/automation"
)

func init() {
	// The plugin has consumed the socket path in its own init. Child tools
	// and the sandbox runner should never try to attach to the same socket.
	_ = os.Unsetenv("MYGO_AUTOMATION")
}
