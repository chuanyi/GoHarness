// Package typertregistry hosts the process-wide Remote registry: every
// business controller registers its endpoints here at Apply time, and
// typert-gateway reads the snapshot at boot to compose the wire catalog
// (browser-facing method list) and the privileged fence (which methods are
// pinned to loopback).
//
// Aligns with dsh @deepseek-ai/dsh-typert-registry.
//
// P0-1 scope:
//   - Register / Snapshot / PrivilegedMethods only.
//   - JSON Schema field is a placeholder string; P0-3 will fill it once
//     jsonschema-go lands.
//
// Out of scope (P0-2+):
//   - schema validation on payload/return.
//   - typed Remote generation (mirrors dsh typert-generator).
package typertregistry

import "sync"

// RemoteKind distinguishes a unary RPC from a stream-mode Remote.
// dsh parallels Remote vs StreamRemote in typert-protocol.
type RemoteKind int

const (
	// RemoteUnary is a one-shot request → response call (POST /api/<method>).
	RemoteUnary RemoteKind = iota
	// RemoteStream is a long-lived channel over /api/remote.mux (open → item*
	// → error? → end). The handler is registered via gateway.RegisterStream.
	RemoteStream
)

// String renders the kind for diagnostics.
func (k RemoteKind) String() string {
	switch k {
	case RemoteUnary:
		return "unary"
	case RemoteStream:
		return "stream"
	default:
		return "unknown"
	}
}

// RemoteDescriptor declares one wire-callable endpoint. Controllers fill
// these in at Apply and the gateway reads the snapshot at boot.
//
// Canonical aliasing: a controller registers ONE descriptor per logical
// endpoint, and the registry stores both the canonical form ("session.create")
// and the slash form ("session/create") under the same record so the HTTP
// path /api/session/create and the envelope method session.create both
// resolve to the same handler.
type RemoteDescriptor struct {
	// Method is the canonical endpoint identifier. Use dot form for legacy
	// RpcMethod endpoints ("session.create") and slash form for stream-mode
	// Remotes ("session/control"). The registry registers BOTH forms so the
	// browser can reach the handler through either.
	Method string
	// Namespace groups endpoints by the dsh Remote they belong to
	// ("session" / "settings" / "workspace" / "subagent" / "plugin-inventory"
	// / "llm"). Used by the loader to build the typed catalog and by the
	// browser to address the correct Remote stub.
	Namespace string
	// Kind selects unary vs stream dispatch.
	Kind RemoteKind
	// Privileged marks methods pinned to loopback (dsh PRIVILEGED_METHODS
	// subset). The gateway's trust fence refuses non-loopback callers.
	Privileged bool
	// Schema is a JSON Schema string describing payload and return shape.
	// Placeholder for P0-1; P0-3 will use jsonschema-go for validation.
	Schema string
	// Summary is a one-line description; surfaced in plugin-inventory and
	// the wire-shape snapshot test for human review.
	Summary string
}

// Registry is the process-level singleton that aggregates Remote
// descriptors. The Plugin() function provides it as the "typertRegistry"
// cordis service; controllers inject it and call Register during Apply.
//
// Concurrency: Register is expected at boot only (one writer per plugin
// during the cascade). The mutex guards against early calls before boot
// finishes and against tests that add entries out of order.
type Registry struct {
	mu          sync.RWMutex
	byMethod    map[string]*RemoteDescriptor   // key = Method
	byNamespace map[string][]*RemoteDescriptor // diagnostic only
}

// NewRegistry returns an empty registry. Plugin() owns the singleton.
func NewRegistry() *Registry {
	return &Registry{
		byMethod:    map[string]*RemoteDescriptor{},
		byNamespace: map[string][]*RemoteDescriptor{},
	}
}
