// Package terminal is the Go port of @deepseek-ai/dsh-terminal:
// the owner-scoped persistent PTY registry. Backends own terminal
// mechanics (ConPTY, forkpty, ssh, etc.); this service owns ids,
// publication, authorization, and awaited cleanup.
//
// dsh parity target (v0.1.6-alpha.2, packages/terminal/terminal/src/index.ts):
//
//   - Service key: "terminals" (cordis Provide; consumers use
//     cordis.GetAs[*terminal.TerminalSessionService](ctx, "terminals"))
//   - Owner identity: agent.ID() string (dsh: exact Agent reference)
//   - Backend contract: TerminalBackend / TerminalBackendSession
//   - Lifecycle fences: spawning → published only after backend
//     setup succeeds; rollback on failure; aborted spawns release
//     reservations
//   - 8 machine-routable error codes: DUPLICATE_BACKEND,
//     DUPLICATE_NAME, FOREIGN_SESSION, NO_BACKEND, NO_SESSION,
//     OWNER_NOT_LIVE, SEND_ACTIVE, SERVICE_DISPOSING
//
// Scope: this package is platform-agnostic. The PTY I/O primitive
// lives in host/subprocess (extended in Commit 2); concrete shells
// (bash / pwsh) live in core/terminal-bash; the 6 model-facing tools
// live in core/tool-terminal.
package terminal

// ServiceName is the cordis service key (dsh ctx.terminals).
const ServiceName = "terminals"

// PluginName is the cordis plugin name registered by init().
const PluginName = "terminals"
