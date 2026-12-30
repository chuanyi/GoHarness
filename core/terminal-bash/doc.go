// Package terminalbash is the local-shell PTY backend for the
// terminal service (dsh packages/terminal/terminal-bash).
//
// It owns the bash/pwsh PTY session lifecycle (initialize readiness,
// interactive send + wait, scrollback read, signal delivery, close)
// and registers one TerminalBackend under the configured type
// (default "shell"). The actual PTY I/O primitive lives in
// host/subprocess.SpawnTerminal (creack/pty / aymanbagabas/go-pty).
//
// dsh parity: packages/terminal/terminal-bash/src/{index,session,
// config,sanitize}.ts.
package terminalbash
