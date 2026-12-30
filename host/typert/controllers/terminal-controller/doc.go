// Package terminalcontroller is the Go port of dsh's
// `@deepseek-ai/dsh-api-terminal-controller`: the typert-gateway wire
// bridge between the browser's `ui-sidebar-terminal` client and the
// core PTY subsystem (core/terminal/TerminalSessionService).
//
// The dsh flow (web-frontend/packages/api/terminal-controller/src/index.ts):
//
//	Browser: "新建终端" dropdown → TerminalGuide calls loadShells()
//	  → POST /api/terminal/shells     (unary)
//	  → menu items returned (e.g. bash, pwsh, zsh, ...)
//
//	Browser: pick a shell → TerminalBody builds environment first
//	  → POST /api/terminal/environment (unary) — returns cwd + limits
//	  → POST /api/terminal/create      (unary) — spawns the PTY
//	  → open /api/remote.mux → terminal/follow stream — snapshot, then output
//
//	Browser: type → POST /api/terminal/write (unary)
//	Browser: resize → POST /api/terminal/resize (unary)
//	Browser: rename → POST /api/terminal/rename (unary)
//	Browser: close  → POST /api/terminal/close (unary)
//
// Offline view (no active agent) reads the retained list via
// /api/terminal/list without activating any agent.
//
// All wire method names use dsh's `${namespace}/${method}` convention.
// The gateway also accepts the legacy dot form (session/control.*
// compatibility), so any existing tests using `terminal.shells` keep
// working too.
//
// History: this controller was added in 2026-09-24 after the FE
// dropped the "unknown method: terminal/shells" + "unknown method:
// terminal/environment" errors that surfaced when opening the sidebar
// "新建终端" dropdown. The existing core/terminal/TerminalSessionService
// (model-facing PTY registry, drives the `terminal_open` /
// `terminal_send` tool set) was always wired; the browser-facing
// Remote API was never ported.
package terminalcontroller
