//go:build windows

// Package terminalptyconpty is the Windows ConPTY backend for the
// terminal service (dsh packages/subprocess/subprocess-local/terminal.ts).
//
// It wraps github.com/aymanbagabas/go-pty (CreatePseudoConsole) and
// provides a host/subprocess.TerminalHandle. The package is
// build-tagged to windows; POSIX builds use terminal-pty-unix.
//
// CGO is required (aymanbagabas/go-pty uses CGO for ConPTY). When
// CGO is disabled, the package compiles but Spawn returns
// "pty unavailable: cgo disabled".
package terminalptyconpty
