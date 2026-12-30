package sessioncontroller

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/subagent"
)

func addressFixture(t *testing.T) (top, child, bare *session.Session) {
	t.Helper()
	store := session.NewStore(cordis.New())
	top = store.Prepare("parent_1", session.PrepareOptions{})
	child = store.PrepareWithSeed("child_1", session.PrepareOptions{ParentSession: "parent_1", Origin: "subagent", DelegationDepth: 1}, 0)
	desc := subagent.SeedDescriptorTurn("child_1", nil, subagent.DescriptorData{
		Version: subagent.SubagentDescriptorVersion, Mode: subagent.DescriptorModeContinuable, Provider: "spawn", Label: "kid",
	})
	child.Append("subagent/descriptor", desc[len(desc)-1].Data)
	// A subagent child with no descriptor (creation window / unsupported).
	bare = store.PrepareWithSeed("child_2", session.PrepareOptions{ParentSession: "parent_1", Origin: "subagent", DelegationDepth: 1}, 0)
	return top, child, bare
}

func TestValidateAddress(t *testing.T) {
	top, child, bare := addressFixture(t)
	sub := func(parent, childID, mode string) sessionAddress {
		return sessionAddress{Kind: "subagent", ParentSessionID: parent, ChildSessionID: childID, Mode: mode}
	}
	cases := []struct {
		name string
		addr sessionAddress
		sess *session.Session
		code string
	}{
		{"top-level session", sessionAddress{Kind: "session", SessionID: "parent_1"}, top, ""},
		{"child through its parent", sub("parent_1", "child_1", "continuable"), child, ""},
		{"child with unknown mode", sub("parent_1", "child_1", "unknown"), child, ""},
		{"child through a session address", sessionAddress{Kind: "session", SessionID: "child_1"}, child, codeAgentBusy},
		{"child through another parent", sub("other", "child_1", "continuable"), child, codeSubagentForbidden},
		{"top-level session through a child address", sub("parent_1", "parent_1", "unknown"), top, codeSubagentForbidden},
		{"mode mismatch", sub("parent_1", "child_1", "one-shot"), child, codeSubagentForbidden},
		{"no descriptor", sub("parent_1", "child_2", "unknown"), bare, codeCatalogDiagnostics},
	}
	for _, c := range cases {
		ae := validateAddress(c.addr, c.sess)
		got := ""
		if ae != nil {
			got = ae.Code
		}
		if got != c.code {
			t.Errorf("%s: code = %q, want %q", c.name, got, c.code)
		}
	}
	if ae := addressNotFound(sub("parent_1", "ghost", "unknown"), "ghost"); ae.Code != codeSubagentNotFound || ae.Details["childSessionId"] != "ghost" {
		t.Fatalf("not found = %+v", ae)
	}
}
