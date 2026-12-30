//go:build !windows

package tuihost

import "os"

// saveConsoleTitle pushes the terminal's title onto the xterm title stack
// and returns a func that pops it back (terminals without the stack
// ignore both sequences).
func saveConsoleTitle() (restore func()) {
	_, _ = os.Stdout.WriteString("\x1b[22;0t")
	return func() { _, _ = os.Stdout.WriteString("\x1b[23;0t") }
}
