//go:build !windows

// Package terminalptyunix is the POSIX PTY backend for the terminal
// service (dsh packages/subprocess/subprocess-local/terminal.ts).
//
// It wraps github.com/creack/pty (forkpty) and provides a
// host/subprocess.TerminalHandle for go-harness. The package is
// build-tagged to !windows; Windows builds use terminal-pty-conpty.
//
// CGO is required (creack/pty is a CGO package). When CGO is
// disabled, the stub variants in creack_disabled_other.go /
// creack_disabled_windows.go take over (compiles; Spawn returns
// "pty unavailable: cgo disabled").
package terminalptyunix
