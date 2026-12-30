// Package spill is the Go port of @deepseek-ai/dsh-spill (Service
// Definition): the ctx service "spillStore" — persist a tool's oversized
// text to a session-scoped artifact and return a model-facing locator plus
// retrieval guidance. Deliberately minimal: saveText and nothing else
// (retention is output-retention's job, replacement is spill-policy's).
package spill

// Owner names the storage namespace for one spilled artifact (dsh
// SpillOwner; the session id groups storage, never an access check).
type Owner struct {
	SessionID string
}

// Source records the tool and call that produced one artifact (dsh
// SpillSource; descriptive only).
type Source struct {
	// Kind is "tool" (default when empty) or "session-reference".
	Kind     string
	ToolName string
	CallID   string
	// SessionID is the referenced session (kind session-reference).
	SessionID string
	Label     string
}

// SaveText is one request to persist text to a spill artifact (dsh
// SaveTextSpill).
type SaveText struct {
	Owner         Owner
	Source        Source
	SuggestedName string
	Content       string
}

// Ref is a saved artifact: locator, exact byte length, retrieval guidance
// (dsh SpillRef).
type Ref struct {
	Locator       string
	Bytes         int
	RetrievalHint string
}

// Store is the spill storage seam (dsh SpillStore abstract class). SaveText
// persists the FULL content verbatim and rejects on real storage failure;
// the caller decides how to degrade.
type Store interface {
	SaveText(input SaveText) (Ref, error)
}
