// L1 tests for session.updateQueue — dsh v0.1.6-alpha.2 parity
// (api/session-controller/src/commands.ts:417-450 + index.ts:362). The
// handler covers:
//   - input validation (sessionId / itemId / action shape)
//   - cold-agent auto-resume via AgentRegistry.Resume
//   - remove: drops the matching inbox entry, fires agent/inbox/removed
//   - edit: rewrites text content blocks, fires agent/inbox/edited
//   - error codes: bad-request, session-not-found, queue-item-not-found
package sessioncontroller

import (
	"encoding/json"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	agentloop "go-harness/core/agent-loop"
	"go-harness/core/attachment"
	"go-harness/core/session"
	"go-harness/llm/llm"

	gateway "go-harness/host/typert/gateway"
)

// inboxSnapshot reads the agent's current inbox via the test seam
// on *agentloop.ReactLoopAgent (the agents registry returns this
// concrete type from Create). Returns nil when the agent is some
// other Agent implementation.
func inboxSnapshot(t *testing.T, a agent.Agent) []llm.Message {
	t.Helper()
	loop, ok := a.(*agentloop.ReactLoopAgent)
	if !ok {
		return nil
	}
	return loop.InboxSnapshot()
}

// TestHandleSessionUpdateQueue_RemoveHappyPath — drop one queued message
// by id; expect {applied: true, itemId: <id>}; agent fires
// agent/inbox/removed; inbox drops the matched item.
func TestHandleSessionUpdateQueue_RemoveHappyPath(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("hello")}},
		{ID: "msg-b", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("world")}},
	})

	removedCh := subscribeInboxRemoved(t, ctx)

	req := sessionUpdateQueueReq{
		SessionID: sess.ID(),
		ItemID:    "msg-a",
		Action:    `{"kind":"remove"}`,
	}
	value, rpcErr := sc.handleSessionUpdateQueue(ctx, req)
	if rpcErr != nil {
		t.Fatalf("rpcErr = %v", rpcErr)
	}
	got, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value type = %T, want map[string]any", value)
	}
	if len(got) != 1 || got["accepted"] != true {
		t.Errorf("value = %v, want {accepted: true} (dsh SessionUpdateQueueValue)", got)
	}

	gotInbox := inboxSnapshot(t, a)
	if len(gotInbox) != 1 || gotInbox[0].ID != "msg-b" {
		t.Fatalf("inbox after remove = %+v, want [msg-b]", gotInbox)
	}

	select {
	case removed := <-removedCh:
		if removed.AgentID != sess.ID() || removed.Message.ID != "msg-a" {
			t.Errorf("removed payload = %+v, want agentID=%s msgID=msg-a",
				removed, sess.ID())
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("agent/inbox/removed did not fire within 500ms")
	}
}

// TestHandleSessionUpdateQueue_EditHappyPath — rewrite content blocks
// of one queued message; expect {applied: true, itemId: <id>}; agent
// fires agent/inbox/edited; the inbox content reflects the new text.
func TestHandleSessionUpdateQueue_EditHappyPath(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("original")}},
	})

	editedCh := subscribeInboxEdited(t, ctx)

	newContent := []llm.ContentBlock{llm.NewTextBlock("revised")}
	req := sessionUpdateQueueReq{
		SessionID: sess.ID(),
		ItemID:    "msg-a",
		Action:    mustMarshalAction(t, map[string]any{"kind": "edit", "content": newContent}),
	}
	if _, rpcErr := sc.handleSessionUpdateQueue(ctx, req); rpcErr != nil {
		t.Fatalf("rpcErr = %v", rpcErr)
	}

	gotInbox := inboxSnapshot(t, a)
	if len(gotInbox) != 1 {
		t.Fatalf("inbox len = %d, want 1", len(gotInbox))
	}
	if gotInbox[0].Content[0].Text != "revised" {
		t.Errorf("content = %+v, want text=revised", gotInbox[0].Content[0])
	}

	select {
	case edited := <-editedCh:
		if edited.Message.ID != "msg-a" || edited.Message.Content[0].Text != "revised" {
			t.Errorf("edited payload = %+v, want msgID=msg-a text=revised", edited)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("agent/inbox/edited did not fire within 500ms")
	}
}

// TestHandleSessionUpdateQueue_MissingItemReturnsQueueItemNotFound —
// remove an id that does not exist; expect session/queue-item-not-found
// with itemId details; inbox unchanged.
func TestHandleSessionUpdateQueue_MissingItemReturnsQueueItemNotFound(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("hello")}},
	})

	req := sessionUpdateQueueReq{
		SessionID: sess.ID(),
		ItemID:    "msg-does-not-exist",
		Action:    `{"kind":"remove"}`,
	}
	value, rpcErr := sc.handleSessionUpdateQueue(ctx, req)
	if rpcErr == nil {
		t.Fatalf("expected rpcErr, got value=%v", value)
	}
	if rpcErr.Code != "session/queue-item-not-found" {
		t.Errorf("code = %q, want session/queue-item-not-found", rpcErr.Code)
	}

	gotInbox := inboxSnapshot(t, a)
	if len(gotInbox) != 1 {
		t.Errorf("inbox mutated after not-found remove: len=%d", len(gotInbox))
	}
}

// TestHandleSessionUpdateQueue_BadRequestCases — empty sessionId,
// empty itemId, malformed action JSON, unsupported action kind, edit
// with non-text block — all should return bad-request without
// mutating the inbox.
func TestHandleSessionUpdateQueue_BadRequestCases(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("hello")}},
	})

	cases := []struct {
		name string
		req  sessionUpdateQueueReq
	}{
		{"empty session", sessionUpdateQueueReq{SessionID: "", ItemID: "x", Action: `{"kind":"remove"}`}},
		{"empty item", sessionUpdateQueueReq{SessionID: sess.ID(), ItemID: "", Action: `{"kind":"remove"}`}},
		{"empty action", sessionUpdateQueueReq{SessionID: sess.ID(), ItemID: "x", Action: ""}},
		{"bad json", sessionUpdateQueueReq{SessionID: sess.ID(), ItemID: "x", Action: `{not-json`}},
		{"unknown kind", sessionUpdateQueueReq{SessionID: sess.ID(), ItemID: "x", Action: `{"kind":"promote"}`}},
		{"edit blank text", sessionUpdateQueueReq{SessionID: sess.ID(), ItemID: "x", Action: `{"kind":"edit","content":[{"type":"text","text":"  "}]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, rpcErr := sc.handleSessionUpdateQueue(ctx, tc.req)
			if rpcErr == nil {
				t.Fatalf("expected rpcErr, got nil")
			}
			if rpcErr.Code != gateway.CodeBadRequest {
				t.Errorf("code = %q, want %q", rpcErr.Code, gateway.CodeBadRequest)
			}
		})
	}

	if got := inboxSnapshot(t, a); len(got) != 1 || got[0].ID != "msg-a" {
		t.Errorf("inbox mutated by rejected calls: %+v", got)
	}
}

// TestHandleSessionUpdateQueue_DshCodes — the codes browser plugins branch
// on (ui-conversation hub.ts / service.ts swallow steer-unavailable and
// queue-item-not-found; InputBar toasts attachment-invalid). Before the
// 0.1.7 alignment Go rejected every steer as bad-request and non-text
// edits as bad-request.
func TestHandleSessionUpdateQueue_DshCodes(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("hello")}},
	})
	cases := []struct {
		name, action, itemID, sessionID, code string
	}{
		{"edit non-text", `{"kind":"edit","content":[{"type":"image","text":"x"}]}`, "msg-a", sess.ID(), "session/attachment-invalid"},
		{"steer idle agent", `{"kind":"steer"}`, "msg-a", sess.ID(), "session/steer-unavailable"},
		{"steer unknown item", `{"kind":"steer"}`, "msg-x", sess.ID(), "session/queue-item-not-found"},
		{"unknown session", `{"kind":"remove"}`, "msg-a", "sess-missing", "session/queue-item-not-found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, rpcErr := sc.handleSessionUpdateQueue(ctx, sessionUpdateQueueReq{SessionID: tc.sessionID, ItemID: tc.itemID, Action: queueActionJSON(tc.action)})
			if rpcErr == nil || rpcErr.Code != tc.code {
				t.Fatalf("err = %+v, want code %s", rpcErr, tc.code)
			}
		})
	}
	if got := inboxSnapshot(t, a); len(got) != 1 || got[0].ID != "msg-a" {
		t.Errorf("inbox mutated by rejected calls: %+v", got)
	}
}

// TestHandleSessionUpdateQueue_ObjectActionDecodes — the browser sends
// `action` as a QueueAction object. Before the fix the request field was a
// Go string, so decoding the real wire payload failed and every queue
// mutation from the UI was rejected as bad-request.
func TestHandleSessionUpdateQueue_ObjectActionDecodes(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Content: []llm.ContentBlock{llm.NewTextBlock("hello")}},
	})
	var req sessionUpdateQueueReq
	wire := `{"sessionId":"` + sess.ID() + `","itemId":"msg-a","action":{"kind":"edit","content":[{"type":"text","text":"edited"}]}}`
	if err := json.Unmarshal([]byte(wire), &req); err != nil {
		t.Fatalf("decode browser payload: %v", err)
	}
	if _, rpcErr := sc.handleSessionUpdateQueue(ctx, req); rpcErr != nil {
		t.Fatalf("rpcErr = %+v", rpcErr)
	}
	if got := inboxSnapshot(t, a); len(got) != 1 || got[0].Content[0].Text != "edited" {
		t.Fatalf("inbox after edit = %+v", got)
	}
}

// ── helpers ──

func setupUpdateQueueTest(t *testing.T) (*cordis.Context, *Controller, *session.Session, agent.Agent) {
	t.Helper()
	// BootForTest installs the real agent-loop factory (ScriptAdapter)
	// so agents.Create returns *agentloop.ReactLoopAgent — required
	// for InboxSnapshot and RunMaintenance-based seeding below.
	ctx := agentloop.BootForTest(t, &agentloop.ScriptAdapter{})
	agents, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")

	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	sc := &Controller{ctx: ctx, gateway: gw, sessions: store, agents: agents}

	sess := store.Prepare("sess-uq", session.PrepareOptions{Cwd: t.TempDir()})
	a, err := sc.agents.Create(ctx, agent.CreateAgentOptions{ID: sess.ID()})
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() { _ = ctx.Dispose() })
	return ctx, sc, sess, a
}

func seedInbox(t *testing.T, a agent.Agent, msgs []llm.Message) {
	t.Helper()
	// The Agent from agentloop.BootForTest is the real
	// *ReactLoopAgent; SeedInboxForTest bypasses the Send→turn-start
	// path so the seeds stay in a.inbox for the test to mutate.
	loop, ok := a.(*agentloop.ReactLoopAgent)
	if !ok {
		t.Fatalf("seedInbox requires *agentloop.ReactLoopAgent, got %T", a)
	}
	loop.SeedInboxForTest(msgs)
}

func mustMarshalAction(t *testing.T, v any) queueActionJSON {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal action: %v", err)
	}
	return queueActionJSON(raw)
}

// subscribeInboxRemoved returns a channel that receives the next
// agent/inbox/removed payload.
func subscribeInboxRemoved(t *testing.T, ctx *cordis.Context) <-chan agent.InboxRemovedPayload {
	t.Helper()
	ch := make(chan agent.InboxRemovedPayload, 1)
	cordis.OnWithOptions(ctx, agent.AgentInboxRemoved,
		cordis.ListenerOptions{Global: true},
		func(p agent.InboxRemovedPayload) { ch <- p })
	return ch
}

// subscribeInboxEdited returns a channel that receives the next
// agent/inbox/edited payload.
func subscribeInboxEdited(t *testing.T, ctx *cordis.Context) <-chan agent.InboxEditedPayload {
	t.Helper()
	ch := make(chan agent.InboxEditedPayload, 1)
	cordis.OnWithOptions(ctx, agent.AgentInboxEdited,
		cordis.ListenerOptions{Global: true},
		func(p agent.InboxEditedPayload) { ch <- p })
	return ch
}

// TestHandleSessionUpdateQueue_RemoveRetiresUploadReceipts: removing a
// queued prompt retires the upload receipts bound to its requestId (dsh
// fileUploads.retirePrompt); receipts of other prompts stay staged.
func TestHandleSessionUpdateQueue_RemoveRetiresUploadReceipts(t *testing.T) {
	ctx, sc, sess, a := setupUpdateQueueTest(t)
	file := attachment.FileAttachmentRef{AttachmentID: "sha256:x", Name: "a.txt", Bytes: 1}
	removed := sc.uploads.stage(sess.ID(), file)
	kept := sc.uploads.stage(sess.ID(), file)
	sc.uploads.BindPrompt(sess.ID(), []string{removed}, "req-a")
	sc.uploads.BindPrompt(sess.ID(), []string{kept}, "req-b")
	seedInbox(t, a, []llm.Message{
		{ID: "msg-a", Role: "user", Source: llm.Source{Kind: llm.SourceUser, RpcID: "req-a"}, Content: []llm.ContentBlock{llm.NewTextBlock("a")}},
		{ID: "msg-b", Role: "user", Source: llm.Source{Kind: llm.SourceUser, RpcID: "req-b"}, Content: []llm.ContentBlock{llm.NewTextBlock("b")}},
	})

	if _, rpcErr := sc.handleSessionUpdateQueue(ctx, sessionUpdateQueueReq{
		SessionID: sess.ID(), ItemID: "msg-a", Action: `{"kind":"remove"}`,
	}); rpcErr != nil {
		t.Fatalf("rpcErr = %v", rpcErr)
	}
	if _, ok := sc.uploads.Resolve(sess.ID(), removed); ok {
		t.Fatal("removed prompt's receipt still staged")
	}
	if _, ok := sc.uploads.Resolve(sess.ID(), kept); !ok {
		t.Fatal("queued prompt's receipt retired by another removal")
	}
}
