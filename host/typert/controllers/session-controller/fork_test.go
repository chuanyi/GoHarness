package sessioncontroller

import (
	"testing"

	"go-harness/llm/llm"
)

// TestSessionFork — dsh session.fork: a source with no completed turn is
// session/fork-unavailable; after one, fork creates a live ordinary child
// seeded with the exact prefix (lineage = prefix length, parentSession set,
// cwd kept) and returns its id. Before the port session.fork was an
// unconditional stub, so the sidebar / shortcut fork always failed.
func TestSessionFork(t *testing.T) {
	_, sc, sess, _ := setupUpdateQueueTest(t)
	if _, rpcErr := sc.handleSessionFork(nil, sessionForkReq{SessionID: sess.ID()}); rpcErr == nil || rpcErr.Code != "session/fork-unavailable" {
		t.Fatalf("fork before any turn = %+v, want session/fork-unavailable", rpcErr)
	}
	sess.Append("turn/start", map[string]any{"turn": 1})
	sess.Append("user/message", llm.NewUserMessage("hello"))
	sess.Append("turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}})
	cut := int64(len(sess.Events()) - 1)

	v, rpcErr := sc.handleSessionFork(nil, sessionForkReq{SessionID: sess.ID()})
	if rpcErr != nil {
		t.Fatalf("fork = %+v", rpcErr)
	}
	childID, _ := v.(map[string]any)["sessionId"].(string)
	child, ok := sc.sessions.Get(childID)
	if !ok {
		t.Fatalf("child %q not live", childID)
	}
	h := child.Header()
	if h.ParentSession != sess.ID() || h.SeedLength != int(cut+1) || h.Cwd != sess.Header().Cwd || h.Origin != "" {
		t.Fatalf("child header = %+v", h)
	}
	if _, live := sc.agents.Get(childID); !live {
		t.Fatal("fork child has no agent")
	}
	evs := child.Events()
	if evs[cut].Type != "turn/end" || evs[cut+1].Type != "session/end-seed" {
		t.Fatalf("child seed tail = %s, %s", evs[cut].Type, evs[cut+1].Type)
	}
	missing := cut + 5
	if _, rpcErr := sc.handleSessionFork(nil, sessionForkReq{SessionID: sess.ID(), AtSeq: &missing}); rpcErr == nil || rpcErr.Code != "session/fork-unavailable" {
		t.Fatalf("fork at a missing seq = %+v", rpcErr)
	}
}
