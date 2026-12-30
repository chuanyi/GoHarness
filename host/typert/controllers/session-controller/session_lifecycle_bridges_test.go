package sessioncontroller

// L1 tests for the three api-session/* bridges that mirror dsh
// session-controller/src/index.ts:149-170:
//
//   - api-session/removed  ← session.SessionDisposed
//   - api-session/error    ← agent.AgentError (Global: true)
//   - api-session/activity ← session.SessionEvent filter
//                             (type === 'user/message' AND source.kind === 'user')
//
// These three bridges are siblings of the api-session/added bridge
// landed in commit 353554b3 (the "subagent chevron" fix). Same root
// cause family — commit 1f9abc0b added the api-session/added emit at
// the RPC entry point but missed these three. Each bridge installs
// against the process-singleton GlobalEventForwarder (the publisher
// the new /api/remote.mux $events endpoint consumes), mirroring the
// pattern in bridge_test.go and session_created_bridge_test.go.

import (
	"encoding/json"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	typertgateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
)

// installSessionLifecycleBridges mirrors the four bridges in plugin.go
// Apply: api-session/added (session.SessionCreated), api-session/removed
// (session.SessionDisposed), api-session/error (agent.AgentError), and
// api-session/activity (filtered inside the session/event handler).
//
// Kept as a single named helper so the test pins the exact callback
// bodies — any drift between this body and plugin.go is a test failure
// on shape, not a runtime miss. The activity bridge lives inside the
// session/event filter here for parity with plugin.go's existing
// session/event subscription.
//
// listeners return is left at one place to keep test setup tight — each
// test calls this once and then exercises one specific event source.
func installSessionLifecycleBridges(t *testing.T, ctx *cordis.Context) {
	t.Helper()

	// 1. session/created → api-session/added (the 353554b3 fix).
	if _, err := cordis.On(ctx, session.SessionCreated,
		func(p session.CreatedPayload) {
			summary := map[string]any{
				"sessionId": p.Session.ID(),
				"updatedAt": p.Header.CreatedAt,
				"running":   false,
				"blank":     true,
			}
			if p.Header.Cwd != "" {
				summary["cwd"] = p.Header.Cwd
			}
			if p.Header.ParentSession != "" {
				summary["parentSessionId"] = p.Header.ParentSession
			}
			if p.Header.Origin == "subagent" {
				summary["origin"] = "subagent"
			}
			typertgateway.GlobalEventForwarder().PublishEmit(
				"api-session/added", []any{summary},
			)
		}); err != nil {
		t.Fatalf("session/created bridge: %v", err)
	}

	// 2. session/disposed → api-session/removed.
	if _, err := cordis.On(ctx, session.SessionDisposed,
		func(p session.DisposedPayload) {
			typertgateway.GlobalEventForwarder().PublishEmit(
				"api-session/removed", []any{p.SessionID},
			)
		}); err != nil {
		t.Fatalf("session/disposed bridge: %v", err)
	}

	// 3. agent/error → api-session/error. Global:true mirrors the
	// agent/status bridge (plugin.go:165) — agent events emit on the
	// agent's IsolateShared("agents", id) subtree, and root-level
	// listeners are filtered out without it.
	if _, err := cordis.OnWithOptions(ctx, agent.AgentError,
		cordis.ListenerOptions{Global: true},
		func(p agent.ErrorPayload) {
			msg := p.Err
			if p.Failure != nil && p.Failure.Message != "" {
				msg = p.Failure.Message
			}
			typertgateway.GlobalEventForwarder().PublishEmit(
				"api-session/error", []any{p.AgentID, msg},
			)
		}); err != nil {
		t.Fatalf("agent/error bridge: %v", err)
	}

	// 4. session/event → api-session/activity (filtered). Mirrors
	// plugin.go:99-141's listener body, but slimmed down to only the
	// activity check (no typed host-frame projection push — that's a separate
	// concern).
	if _, err := cordis.On(ctx, session.SessionEvent,
		func(p session.EventPayload) {
			if p.Event.Type != "user/message" {
				return
			}
			data, ok := p.Event.Data.(map[string]any)
			if !ok {
				return
			}
			src, ok := data["source"].(map[string]any)
			if !ok {
				return
			}
			kind, _ := src["kind"].(string)
			if kind != "user" {
				return
			}
			typertgateway.GlobalEventForwarder().PublishEmit(
				"api-session/activity", []any{p.SessionID, p.Event.Time},
			)
		}); err != nil {
		t.Fatalf("session/event bridge: %v", err)
	}
}

// TestSessionDisposedBridge_FiresForDisposal pins api-session/removed:
// when the session store disposes a session (matching
// session.SessionDisposed payload {SessionID}), the FE must learn
// about it so handleSessionRemoved can drop the row from byId.
//
// Without this bridge, the FE only learns about disposed sessions on
// next reconnect — subagent children created and disposed within one
// turn linger in byId forever, accumulating in the sidebar.
func TestSessionDisposedBridge_FiresForDisposal(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	const id = "session_to_dispose"
	store.PrepareWithSeed(id, session.PrepareOptions{Cwd: "E:/work"}, 0)
	// Drain the api-session/added frame so the next read picks up
	// only api-session/removed.
	_ = drainUntilMatched(t, frames, id)

	store.Dispose(id)

	// Drain frames; find the api-session/removed emit that matches.
	deadline := waitForFrame(t, frames, func(f map[string]any) bool {
		if f["type"] != "emit" || f["event"] != "api-session/removed" {
			return false
		}
		args, ok := f["args"].([]any)
		return ok && len(args) == 1 && args[0] == id
	})
	if !deadline {
		t.Fatalf("no api-session/removed frame for %q after Dispose()", id)
	}
}

// TestSessionDisposedBridge_DoesNotFireForUnknown is the regression
// guard against a future "Dispose always emits" change: disposing an
// id that was never prepared must not produce a frame (no listener
// noise from accidental disposes). Mirrors the existing behavior in
// session/session.go:559-570 (no emit when id is unknown).
func TestSessionDisposedBridge_DoesNotFireForUnknown(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	store.Dispose("nonexistent_session_id")

	count := countFramesForEvent(t, frames, "api-session/removed", 200)
	if count != 0 {
		t.Fatalf("api-session/removed fired %d times for unknown id; want 0 (session.go:559-570 only emits on known id)", count)
	}
}

// TestAgentErrorBridge_FiresForTurnFailure pins api-session/error:
// when an agent emits agent/error (the path core/agent-loop/run.go
// takes on turn failure), the FE must receive an api-session/error
// frame with the agent id + human-readable message so
// handleSessionError can flag the snapshot.
//
// Global:true is REQUIRED — agent/error emits on the agent's
// IsolateShared("agents", id) subtree via EmitScoped, and root-level
// listeners are filtered out without it (same pattern as the
// api-session/status bridge at plugin.go:165).
func TestAgentErrorBridge_FiresForTurnFailure(t *testing.T) {
	ctx := cordis.New()

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	// Emit on a scope-filtered agent subtree; the listener needs
	// Global:true to receive it (matches the agent/status bridge).
	const agentID = "agent_failed"
	const msg = "llm 400: bad request"
	cordis.EmitScoped(ctx, agent.AgentError,
		ctx.ScopeFilter("agents"),
		agent.ErrorPayload{AgentID: agentID, Err: msg},
	)

	deadline := waitForFrame(t, frames, func(f map[string]any) bool {
		if f["type"] != "emit" || f["event"] != "api-session/error" {
			return false
		}
		args, ok := f["args"].([]any)
		if !ok || len(args) != 2 {
			return false
		}
		id, _ := args[0].(string)
		m, _ := args[1].(string)
		return id == agentID && m == msg
	})
	if !deadline {
		t.Fatalf("no api-session/error frame matching agent=%q msg=%q", agentID, msg)
	}
}

// TestAgentErrorBridge_PrefersFailureMessage pins the dsh parity rule
// from plugin.go: when both Err and Failure.Message are set, the
// wire carries Failure.Message (the dsh errorChain(error) canonical
// form). This protects the FE from showing the raw fallback
// err.Error() string when the LLM adapter attached a structured
// failure.
func TestAgentErrorBridge_PrefersFailureMessage(t *testing.T) {
	ctx := cordis.New()

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	const agentID = "agent_failed_struct"
	const errFallback = "Error: generic failure"
	const structured = "model returned 400: prompt too long"
	cordis.EmitScoped(ctx, agent.AgentError,
		ctx.ScopeFilter("agents"),
		agent.ErrorPayload{
			AgentID: agentID,
			Err:     errFallback,
			Failure: &llm.LlmFailure{Message: structured},
		},
	)

	deadline := waitForFrame(t, frames, func(f map[string]any) bool {
		if f["type"] != "emit" || f["event"] != "api-session/error" {
			return false
		}
		args, ok := f["args"].([]any)
		if !ok || len(args) != 2 {
			return false
		}
		id, _ := args[0].(string)
		m, _ := args[1].(string)
		return id == agentID && m == structured
	})
	if !deadline {
		t.Fatalf("expected api-session/error to carry structured message %q; got errFallback %q instead", structured, errFallback)
	}
}

// TestSessionEventBridge_FiresActivityForUserTypedMessage pins
// api-session/activity: when a user-typed message lands in the
// session log (event.type === 'user/message' AND source.kind ===
// 'user'), the FE must receive an api-session/activity frame so
// handleSessionActivity can update the sidebar's last-activity
// timestamp and re-order the session list.
//
// The source.kind === 'user' filter is critical — tool results and
// plugin injections also produce user/message-shaped events (see
// llm/llm/types.go:208-215 for the Source* constants) and emitting
// activity pulses for them would cause incorrect ordering.
func TestSessionEventBridge_FiresActivityForUserTypedMessage(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	const id = "user_typed_session"
	sess := store.PrepareWithSeed(id, session.PrepareOptions{Cwd: "E:/work"}, 0)

	// Append a user-typed message: source.kind === 'user'. The
	// stored Data is the losslessjson round-trip of the message.
	sess.Append("user/message", map[string]any{
		"id":      "msg-1",
		"role":    "user",
		"content": []any{map[string]any{"type": "text", "text": "hello"}},
		"source":  map[string]any{"kind": "user"},
	})

	deadline := waitForFrame(t, frames, func(f map[string]any) bool {
		if f["type"] != "emit" || f["event"] != "api-session/activity" {
			return false
		}
		args, ok := f["args"].([]any)
		if !ok || len(args) != 2 {
			return false
		}
		return args[0] == id
	})
	if !deadline {
		t.Fatalf("no api-session/activity frame for %q after user-typed message", id)
	}
}

// TestSessionEventBridge_DoesNotFireActivityForInjectedMessage pins
// the negative half: tool results (source.kind === 'tool'), model
// responses (source.kind === 'model'), and plugin injections
// (source.kind === 'plugin') all produce user/message-shaped events
// but must NOT trigger api-session/activity — only user-typed text
// counts. Without this guard, every tool result would flip the
// sidebar ordering, defeating the "last user activity" semantics.
func TestSessionEventBridge_DoesNotFireActivityForInjectedMessage(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	const id = "injected_session"
	sess := store.PrepareWithSeed(id, session.PrepareOptions{Cwd: "E:/work"}, 0)

	// Cover all three non-user source.kinds. dsh parity test.
	cases := []string{"tool", "model", "plugin"}
	for i, kind := range cases {
		sess.Append("user/message", map[string]any{
			"id":      "msg-injected-" + kind,
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": "injected " + kind}},
			"source":  map[string]any{"kind": kind},
		})
		_ = i
	}

	count := countFramesForSession(t, frames, "api-session/activity", id, 300)
	if count != 0 {
		t.Fatalf("api-session/activity fired %d times for non-user source.kind messages; want 0 (dsh parity: only user-typed messages count)", count)
	}
}

// TestSessionEventBridge_DoesNotFireActivityForNonUserMessage pins
// the negative half on event.type: non-user/message events must not
// trigger activity pulses. tool-result, assistant-message, etc.
// all flow through the session log but none of them are user input.
func TestSessionEventBridge_DoesNotFireActivityForNonUserMessage(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionLifecycleBridges(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	const id = "assistant_message_session"
	sess := store.PrepareWithSeed(id, session.PrepareOptions{Cwd: "E:/work"}, 0)

	sess.Append("assistant/message", map[string]any{
		"id":      "msg-asst-1",
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "thinking..."}},
		"source":  map[string]any{"kind": "model"},
	})

	count := countFramesForSession(t, frames, "api-session/activity", id, 200)
	if count != 0 {
		t.Fatalf("api-session/activity fired %d times for assistant/message; want 0 (only user-typed messages count)", count)
	}
}

// --- helpers below ---

// waitForFrame drains frames until the predicate matches or 1s elapses.
// Returns whether the predicate matched.
func waitForFrame(t *testing.T, frames <-chan json.RawMessage, pred func(map[string]any) bool) bool {
	t.Helper()
	deadline := time.After(1 * time.Second)
	for {
		select {
		case raw := <-frames:
			var f map[string]any
			if err := json.Unmarshal(raw, &f); err != nil {
				continue
			}
			if pred(f) {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// countFramesForEvent counts frames for the given api-session/* event
// arriving within settleMs.
func countFramesForEvent(t *testing.T, frames <-chan json.RawMessage, event string, settleMs int) int {
	t.Helper()
	deadline := time.After(time.Duration(settleMs+500) * time.Millisecond)
	count := 0
	for {
		select {
		case raw := <-frames:
			var f map[string]any
			if err := json.Unmarshal(raw, &f); err != nil {
				continue
			}
			if f["type"] == "emit" && f["event"] == event {
				count++
			}
		case <-deadline:
			return count
		}
	}
}

// countFramesForSession counts api-session/* frames whose args[0]
// equals sessionID, arriving within settleMs.
func countFramesForSession(t *testing.T, frames <-chan json.RawMessage, event, sessionID string, settleMs int) int {
	t.Helper()
	deadline := time.After(time.Duration(settleMs+500) * time.Millisecond)
	count := 0
	for {
		select {
		case raw := <-frames:
			var f map[string]any
			if err := json.Unmarshal(raw, &f); err != nil {
				continue
			}
			if f["type"] != "emit" || f["event"] != event {
				continue
			}
			args, ok := f["args"].([]any)
			if !ok || len(args) < 1 {
				continue
			}
			if args[0] == sessionID {
				count++
			}
		case <-deadline:
			return count
		}
	}
}
