// Package file-reference is the Go port of
// @deepseek-ai/dsh-file-reference: the workspace-file-mention seam.
// The frontend's @-trigger source (ui-reference) calls
// ctx.remote.fileReferences.list(sessionId, query, signal) and renders the
// returned candidates as autocomplete items.
//
// Design notes (vs dsh):
//   - The seam package owns the cordis service Definition and the
//     Candidate wire shape; implementations (local fuzzy walks) Provide
//     their own Service over the slot defined here.
//   - Cwd lookup is the host's responsibility: implementations receive an
//     AgentCtx with Cwd() rather than importing the session controller
//     directly (decouples the seam from session lifecycle).
//   - The local implementation (file-reference-local) does an in-process
//     walk with substring/prefix ranking; the dsh side uses an
//     amortized fuzzy index. We keep the simpler walk until volume or
//     latency justify the index.
package filereference

// PluginName is the cordis plugin name (dsh 'file-reference').
const PluginName = "file-reference"

// ServiceName is the cordis service key (dsh ctx.fileReferences).
const ServiceName = "fileReferences"

// Kind is the candidate kind inside FileReferenceCandidate
// (dsh types.ts: 'file' | 'directory').
type Kind string

const (
	KindFile      Kind = "file"
	KindDirectory Kind = "directory"
)

// Candidate is one mention row emitted by Service.List. dsh parity:
// { path, kind } — the frontend's ui-reference collapses these into a
// single chip; the kind toggles whether a trailing slash is appended.
type Candidate struct {
	Path string `json:"path"`
	Kind Kind   `json:"kind"`
}

// AgentCtx is the per-call context the host passes to Service.List. We
// keep it minimal: the cwd is enough for the local implementation, and
// the Signal lets callers cancel an in-flight keystroke lookup.
type AgentCtx struct {
	Cwd    string
	Signal Signal
}

// Signal is the cancellation primitive; mirrors AbortSignal in dsh.
// Implementations type-assert from *cordis.Context if they want abort
// awareness, otherwise they can ignore it.
type Signal interface {
	// Done returns a channel that's closed when the call should abort.
	Done() <-chan struct{}
	// Err returns the cancellation reason (nil if not canceled).
	Err() error
}
