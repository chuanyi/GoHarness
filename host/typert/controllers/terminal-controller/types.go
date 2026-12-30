package terminalcontroller

// ServiceName is the cordis service key for the controller.
const ServiceName = "terminalController"

// WebTerminalID is the browser-facing identity for one terminal within
// a Session. The user supplies it (TerminalCreateRequest.id); the
// controller persists it as the public id and maps to an internal
// core/terminal pty-* session id for actual PTY operations.
type WebTerminalID string

// TerminalAttachmentID is the per-attachment input key (one terminal
// may have one writable attachment at a time).
type TerminalAttachmentID string

// TerminalShell is one discovered executable (dsh types.ts:27-31).
type TerminalShell struct {
	Path string   `json:"path"`
	Args []string `json:"args"`
	Name string   `json:"name"`
}

// TerminalEnvironment is the cwd + limits (dsh types.ts:34-40).
type TerminalEnvironment struct {
	Cwd           string `json:"cwd"`
	MaxInputBytes int    `json:"maxInputBytes"`
	MaxCols       int    `json:"maxCols"`
	MaxRows       int    `json:"maxRows"`
	Scrollback    int    `json:"scrollback"`
}

// WebTerminalInfo is the public-facing info (dsh types.ts:43-55).
// `controllerId` is set when one attachment currently holds write
// control; absent on read-only / unowned windows.
type WebTerminalInfo struct {
	ID           WebTerminalID         `json:"id"`
	Title        string                `json:"title"`
	Shell        TerminalShell         `json:"shell"`
	Cwd          string                `json:"cwd"`
	Cols         int                   `json:"cols"`
	Rows         int                   `json:"rows"`
	State        string                `json:"state"` // "running" | "exited" | "failed"
	ExitCode     *int                  `json:"exitCode"`
	Error        string                `json:"error,omitempty"`
	ControllerID *TerminalAttachmentID `json:"controllerId,omitempty"`
}

// TerminalCreateRequest is the create-time request (dsh types.ts:58-64).
type TerminalCreateRequest struct {
	ShellPath string        `json:"shellPath,omitempty"`
	ID        WebTerminalID `json:"id"`
	Cols      int           `json:"cols"`
	Rows      int           `json:"rows"`
}

// TerminalRetentionFrame is the lone frame yielded by terminal/retain
// (dsh types.ts:22-24). Acknowledge the hold and keep the stream open
// until the client cancels.
type TerminalRetentionFrame struct {
	Type string `json:"type"` // always "retained"
}

// TerminalFrame is the wire-level streamed frame. dsh's zod schema
// (terminal-controller/src/types.ts:67-71) treats the three variants
// as a discriminated union with disjoint fields:
//
//	| { type: 'snapshot', sequence, screen, info }
//	| { type: 'output',   sequence, data                }  // ← NO info
//	| { type: 'state',                  info           }  // ← NO sequence
//
// The FE's wire-shape parser does not enforce the schema strictly
// (the value field is `unknown` in the Remote stream envelope), but
// the typed TerminalView consumer still expects each variant to
// carry exactly its declared fields. An output frame that ships an
// empty `info: {id:"", ...}` causes the FE's discriminated-union
// narrowing to fail — surfaced to the user as "终端画面传输异常,
// 请重新连接" (locales.ts:23).
//
// We model Info as *WebTerminalInfo so it serializes only when set.
// Snapshot frames emit it (always set), output/state emit a nil
// pointer (omitted by encoding/json).
type TerminalFrame struct {
	Type     string `json:"type"`     // "snapshot" | "output" | "state"
	Sequence int    `json:"sequence"` // dsh FE reads this even when 0; omitempty would drop it
	// Screen must serialize even when "" — a freshly created terminal's
	// first snapshot has empty scrollback (no output pumped yet), and
	// `omitempty` on a string drops the key entirely on the zero value.
	// The FE (terminal.tsx TerminalScreen) unconditionally calls
	// `xterm.write(frame.screen, ...)` for a snapshot frame; a missing
	// key decodes to `undefined`, and xterm.js's write() throws
	// "Cannot read properties of undefined (reading 'length')" —
	// surfaced to the user as a crashed sidebar pane (slot entry
	// crashed in 'sidebar.right.pane.tab'), not the graceful
	// "终端画面传输异常" this project already fixed for the sibling
	// Sequence/Info fields (commit 1e61de0c). Same bug family, same fix.
	Screen string           `json:"screen"`
	Data   string           `json:"data,omitempty"`
	Info   *WebTerminalInfo `json:"info,omitempty"`
}

// ── Unary request shapes ──────────────────────────────────────────────

type terminalShellsReq struct {
	AgentID string `json:"agentId"`
}

type terminalEnvironmentReq struct {
	AgentID string `json:"agentId"`
}

type terminalListReq struct {
	SessionID string `json:"sessionId"`
}

type terminalCreateReq struct {
	AgentID   string        `json:"agentId"`
	ShellPath string        `json:"shellPath,omitempty"`
	ID        WebTerminalID `json:"id"`
	Cols      int           `json:"cols"`
	Rows      int           `json:"rows"`
}

type terminalWriteReq struct {
	AgentID      string               `json:"agentId"`
	ID           WebTerminalID        `json:"id"`
	AttachmentID TerminalAttachmentID `json:"attachmentId"`
	Data         string               `json:"data"`
}

type terminalResizeReq struct {
	AgentID      string               `json:"agentId"`
	ID           WebTerminalID        `json:"id"`
	AttachmentID TerminalAttachmentID `json:"attachmentId"`
	Cols         int                  `json:"cols"`
	Rows         int                  `json:"rows"`
}

type terminalRenameReq struct {
	AgentID string        `json:"agentId"`
	ID      WebTerminalID `json:"id"`
	Title   string        `json:"title"`
}

type terminalCloseReq struct {
	AgentID string        `json:"agentId"`
	ID      WebTerminalID `json:"id"`
}

// ── Stream request shapes ─────────────────────────────────────────────

type terminalFollowReq struct {
	AgentID      string               `json:"agentId"`
	ID           WebTerminalID        `json:"id"`
	AttachmentID TerminalAttachmentID `json:"attachmentId"`
}

type terminalRetainReq struct {
	SessionID string        `json:"sessionId"`
	ID        WebTerminalID `json:"id"`
}

// ── Internal helpers ─────────────────────────────────────────────────

// terminalID returns a new WebTerminalID if raw is well-formed.
// dsh validates /^[\w-]{1,128}$/u (terminal-controller/src/index.ts:160).
func parseWebTerminalID(raw string) (WebTerminalID, bool) {
	if raw == "" || len(raw) > 128 {
		return "", false
	}
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-':
		default:
			return "", false
		}
	}
	return WebTerminalID(raw), true
}

// ── Internal: mapping to core/terminal types ─────────────────────────
