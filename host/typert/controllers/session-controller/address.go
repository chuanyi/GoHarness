package sessioncontroller

import (
	"fmt"

	"go-harness/core/session"
	"go-harness/core/subagent"
)

// Address failure codes (dsh session-controller history.ts).
const (
	codeAgentBusy          = "session/agent-busy"
	codeSubagentNotFound   = "subagent/not-found"
	codeSubagentForbidden  = "subagent/unauthorized"
	codeCatalogDiagnostics = "subagent/catalog-diagnostic"
)

// sessionAddress is dsh SessionAddress as page / follow decode it:
// {kind:'session', sessionId} or {kind:'subagent', parentSessionId,
// childSessionId, mode} (plus the legacy `id` alias).
type sessionAddress struct {
	Kind            string `json:"kind"`
	ID              string `json:"id"`
	SessionID       string `json:"sessionId"`
	ParentSessionID string `json:"parentSessionId"`
	ChildSessionID  string `json:"childSessionId"`
	Mode            string `json:"mode"`
}

// isSubagent reports a child address (kind subagent, or a bare childSessionId).
func (a sessionAddress) isSubagent() bool { return a.Kind == "subagent" || a.ChildSessionID != "" }

// addressError is one address rejection (dsh RemoteError code + details).
type addressError struct {
	Code    string
	Message string
	Details map[string]any
}

// addressNotFound is dsh rejectNotFound.
func addressNotFound(a sessionAddress, id string) *addressError {
	if a.isSubagent() {
		return &addressError{Code: codeSubagentNotFound, Message: "subagent is unavailable",
			Details: map[string]any{"parentSessionId": a.ParentSessionID, "childSessionId": a.ChildSessionID}}
	}
	return &addressError{Code: "session/not-found", Message: fmt.Sprintf("session %q not found", id), Details: map[string]any{"sessionId": id}}
}

// validateAddress is dsh validateAddress: a subagent child is readable only
// through its durable parent's address, with a readable descriptor whose
// mode matches; a session address must not name a subagent child.
func validateAddress(a sessionAddress, sess *session.Session) *addressError {
	h := sess.Header()
	if !a.isSubagent() {
		if h.Origin == subagentOrigin {
			return &addressError{Code: codeAgentBusy, Message: "subagent Sessions require their durable parent address",
				Details: map[string]any{"reason": "use subagent delivery for this child session"}}
		}
		return nil
	}
	if h.Origin != subagentOrigin || h.ParentSession != a.ParentSessionID {
		return &addressError{Code: codeSubagentForbidden, Message: "subagent does not belong to the supplied parent",
			Details: map[string]any{"childSessionId": a.ChildSessionID}}
	}
	d, ok, err := subagent.FoldDescriptor(sess.Events(), h.SeedLength)
	if err != nil || !ok {
		reason, what := "unsupported", "unavailable"
		if err != nil {
			reason, what = "corrupt", "corrupt"
		}
		return &addressError{Code: codeCatalogDiagnostics, Message: "subagent descriptor is " + what,
			Details: map[string]any{"parentSessionId": a.ParentSessionID, "childSessionId": a.ChildSessionID, "reason": reason}}
	}
	if a.Mode != "" && a.Mode != "unknown" && d.Mode != a.Mode {
		return &addressError{Code: codeSubagentForbidden, Message: "subagent mode does not match the supplied address",
			Details: map[string]any{"childSessionId": a.ChildSessionID}}
	}
	return nil
}
