package sessioncontroller

import (
	"testing"

	"go-harness/core/session"
	"go-harness/core/subagent"
	"go-harness/llm/llm"
)

// TestSessionPageSubagentAddress — dsh SessionAddress {kind:'subagent',
// parentSessionId, childSessionId, mode} reads the child's own log (the
// browser pages older continuable-child history this way). Before the fix
// session/page ignored childSessionId and answered "address required".
func TestSessionPageSubagentAddress(t *testing.T) {
	_, sc, parent, _ := setupUpdateQueueTest(t)
	child := sc.sessions.PrepareWithSeed("child-page", session.PrepareOptions{
		Cwd: t.TempDir(), ParentSession: parent.ID(), Origin: "subagent", DelegationDepth: 1,
	}, 0)
	desc := subagent.SeedDescriptorTurn(child.ID(), nil, subagent.DescriptorData{
		Version: subagent.SubagentDescriptorVersion, Mode: subagent.DescriptorModeContinuable, Provider: "spawn", Label: "kid",
	})
	child.Append("subagent/descriptor", desc[len(desc)-1].Data)
	child.Append("user/message", llm.NewUserMessage("child history"))

	var req sessionHistoryReq
	req.Address.Kind = "subagent"
	req.Address.ParentSessionID = parent.ID()
	req.Address.ChildSessionID = child.ID()
	req.Address.Mode = "continuable"
	v, rpcErr := sc.handleSessionHistory(nil, req)
	if rpcErr != nil {
		t.Fatalf("rpcErr = %+v", rpcErr)
	}
	page, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("value type = %T", v)
	}
	records, _ := page["records"].([]map[string]any)
	if len(records) == 0 {
		t.Fatalf("records = %v, want the child's user/message", page["records"])
	}

	// dsh validateAddress: the child is readable only through its durable
	// parent (Go used to serve any childSessionId under any parent).
	req.Address.ParentSessionID = "someone-else"
	if _, rpcErr := sc.handleSessionHistory(nil, req); rpcErr == nil || rpcErr.Code != codeSubagentForbidden {
		t.Fatalf("foreign parent rpcErr = %+v, want %s", rpcErr, codeSubagentForbidden)
	}
	// A missing child under a subagent address is subagent/not-found.
	req.Address.ParentSessionID = parent.ID()
	req.Address.ChildSessionID = "ghost-child"
	if _, rpcErr := sc.handleSessionHistory(nil, req); rpcErr == nil || rpcErr.Code != codeSubagentNotFound {
		t.Fatalf("missing child rpcErr = %+v, want %s", rpcErr, codeSubagentNotFound)
	}
}
