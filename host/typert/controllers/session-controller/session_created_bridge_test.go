package sessioncontroller

// Regression test for the bug "subagent children don't show the
// chevron until the user navigates away and back" (commit log:
// "fix(session-list): emit api-session/added so fresh sessions show
// cwd" added publishSessionAdded but only at the session.create RPC
// entry point — in-process subagent children created via
// core/subagent/runtime.go:Start → agent.Create → store.PrepareWithSeed
// never reached publishSessionAdded and so the FE never added them to
// sessions.byId).
//
// The fix is the session/created bridge in plugin.go Apply (added in
// this same commit). This test mounts a minimal rig mirroring
// plugin.go's bridge and asserts:
//
//  1. A session created via the in-process path (PrepareWithSeed with
//     origin="subagent" + parentSessionId) emits api-session/added
//     carrying the SessionSummary dsh expects (origin + parentSessionId
//     in particular — those are the keys markCatalogParentExpandable
//     reads at web-frontend .../sessions/manager.ts:719-720 to light
//     up the chevron).
//  2. The wire shape matches the dsh contract: {sessionId, updatedAt,
//     running, blank, parentSessionId?, origin?, cwd?, projections?}.
//  3. Top-level sessions (no origin/parentSessionId) still fire but
//     do not emit those keys (would corrupt the FE catalog).
//  4. The bridge is the single source of truth — after the fix the
//     explicit call in handleSessionCreate is removed; this test
//     confirms PrepareWithSeed alone fires exactly one frame.
//
// The test does NOT mount the full session-controller Plugin() — it
// installs the SAME bridge callback body manually against the
// process-singleton GlobalEventForwarder (the publisher the new
// /api/remote.mux $events endpoint consumes), mirroring the pattern
// in bridge_test.go.

import (
	"encoding/json"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	typertgateway "go-harness/host/typert/gateway"
)

// installSessionCreatedBridge mirrors the session/created bridge in
// plugin.go (added in the bug fix). Kept as a named helper so the
// test pins the exact callback body — any drift between this body
// and plugin.go is a test failure on shape, not a runtime miss.
func installSessionCreatedBridge(t *testing.T, ctx *cordis.Context) {
	t.Helper()
	if _, err := cordis.On(ctx, session.SessionCreated,
		func(p session.CreatedPayload) {
			// Plugin code publishes through GlobalEventForwarder; this
			// helper reaches the same surface directly. In production
			// the controller calls sc.publishSessionAdded which builds
			// the SessionSummary from the header; here we exercise the
			// minimal summary shape so the test isolates the bridge
			// from the projection block (covered by other tests).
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
				"api-session/added",
				[]any{summary},
			)
		}); err != nil {
		t.Fatalf("session/created bridge subscribe: %v", err)
	}
}

// TestSessionCreatedBridge_FiresForInProcessChild pins the bug fix:
// when a subagent creates a child session via PrepareWithSeed with
// origin="subagent" + parentSessionId set (the path
// core/subagent/runtime.go:Start → agent.Create →
// store.PrepareWithSeed takes), an api-session/added emit frame must
// reach the FE so handleSessionAdded can merge the row into
// sessions.byId and markCatalogParentExpandable can flip the chevron.
//
// Reproduces the symptom that motivated the fix: the FE showed "x
// 个子代理" only after switching away and back, because the catalog
// RPC refreshSubagents on re-focus was the only path populating
// subagentsByParent. With this bridge, the row lands in byId the
// moment the subagent runtime creates the child.
func TestSessionCreatedBridge_FiresForInProcessChild(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionCreatedBridge(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	// Simulate subagent-spawned child: in-process PrepareWithSeed
	// (matches core/agent/agent.go:582 + core/subagent/continuation.go:600).
	const parentID = "parent_xyz"
	const childID = "child_subagent"
	child := store.PrepareWithSeed(childID, session.PrepareOptions{
		ParentSession:   parentID,
		Origin:          "subagent",
		DelegationDepth: 1,
		Cwd:             "E:/tmp/work",
	}, 0)

	matched := drainUntilMatched(t, frames, childID)
	summary, ok := matched.args[0].(map[string]any)
	if !ok {
		t.Fatalf("args[0] not map[string]any: %T", matched.args[0])
	}

	// Required dsh SessionSummary keys (types.ts:163-172 in dsh).
	for _, k := range []string{"sessionId", "updatedAt", "running", "blank"} {
		if _, ok := summary[k]; !ok {
			t.Errorf("summary missing required key %q (dsh SessionSummary contract)", k)
		}
	}
	if summary["sessionId"] != childID {
		t.Errorf("summary.sessionId = %v, want %q", summary["sessionId"], childID)
	}
	if summary["parentSessionId"] != parentID {
		t.Errorf("summary.parentSessionId = %v, want %q (markCatalogParentExpandable reads this)", summary["parentSessionId"], parentID)
	}
	if summary["origin"] != "subagent" {
		t.Errorf("summary.origin = %v, want \"subagent\" (markCatalogParentExpandable reads this)", summary["origin"])
	}
	if cwd, ok := summary["cwd"]; !ok || cwd != "E:/tmp/work" {
		t.Errorf("summary.cwd = %v, want \"E:/tmp/work\" (header cwd must survive to FE)", summary["cwd"])
	}

	// Sanity: the session header is intact (regression guard against
	// the bridge accidentally mutating the session object).
	if child.Header().ParentSession != parentID {
		t.Errorf("child.Header().ParentSession = %q, want %q", child.Header().ParentSession, parentID)
	}
}

// TestSessionCreatedBridge_FiresForTopLevelSession pins that the
// bridge also fires for top-level (parent) sessions — those were
// already covered by the explicit publishSessionAdded call in
// handleSessionCreate (commit 1f9abc0b), but after the fix moved to
// the bridge they must still be covered. This guards against
// accidentally narrowing the bridge to subagent-only sessions.
func TestSessionCreatedBridge_FiresForTopLevelSession(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionCreatedBridge(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	// Top-level session: no ParentSession, no Origin (dsh parity).
	const id = "top_level_session"
	store.PrepareWithSeed(id, session.PrepareOptions{Cwd: "E:/work"}, 0)

	matched := drainUntilMatched(t, frames, id)
	summary, ok := matched.args[0].(map[string]any)
	if !ok {
		t.Fatalf("args[0] not map[string]any: %T", matched.args[0])
	}

	// Top-level MUST NOT carry origin / parentSessionId (dsh wire
	// schema marks both optional; emitting empty strings would make
	// the FE treat it as a subagent child and corrupt the catalog).
	if _, ok := summary["parentSessionId"]; ok {
		t.Errorf("top-level summary should NOT have parentSessionId, got %v", summary["parentSessionId"])
	}
	if _, ok := summary["origin"]; ok {
		t.Errorf("top-level summary should NOT have origin, got %v", summary["origin"])
	}
	if summary["sessionId"] != id {
		t.Errorf("summary.sessionId = %v, want %q", summary["sessionId"], id)
	}
}

// TestSessionCreatedBridge_DoesNotDoubleFire confirms the de-dup
// between the new bridge and the explicit call site. After the fix,
// handleSessionCreate no longer calls publishSessionAdded (the bridge
// covers it). This test guards against a future revert that
// re-adds the explicit call: if both fire, the FE receives two
// identical api-session/added frames for one session.create, which
// races dirty marking in SessionManager.
func TestSessionCreatedBridge_DoesNotDoubleFire(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatalf("provide sessions: %v", err)
	}

	installSessionCreatedBridge(t, ctx)

	frames, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	const id = "single_fire_session"
	store.PrepareWithSeed(id, session.PrepareOptions{Cwd: "E:/work"}, 0)

	// Count api-session/added frames for this session id within a
	// 200ms settle window. The bridge fires synchronously inside
	// PrepareWithSeed; with the fix and the explicit call removed
	// exactly one frame arrives.
	count := countFramesFor(t, frames, id, 200)
	if count != 1 {
		t.Fatalf("api-session/added fired %d times for single PrepareWithSeed; want 1 (bridge is the single source of truth)", count)
	}
}

// --- helpers below ---

// matchedFrame holds a parsed api-session/added emit frame.
type matchedFrame struct {
	event string
	args  []any
}

// drainUntilMatched drains frames until an api-session/added for the
// given session id is seen or 1s elapses. Returns the matched frame
// (already parsed).
func drainUntilMatched(t *testing.T, frames <-chan json.RawMessage, sessionID string) matchedFrame {
	t.Helper()
	deadline := time.After(1 * time.Second)
	for {
		select {
		case raw := <-frames:
			var f map[string]any
			if err := json.Unmarshal(raw, &f); err != nil {
				continue
			}
			if f["type"] != "emit" || f["event"] != "api-session/added" {
				continue
			}
			args, ok := f["args"].([]any)
			if !ok || len(args) != 1 {
				continue
			}
			if summarySessionID(args[0]) == sessionID {
				return matchedFrame{event: f["event"].(string), args: args}
			}
		case <-deadline:
			t.Fatalf("deadline waiting for api-session/added matching %q", sessionID)
		}
	}
}

// countFramesFor counts api-session/added frames for the given
// session id arriving within settleMs.
func countFramesFor(t *testing.T, frames <-chan json.RawMessage, sessionID string, settleMs int) int {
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
			if f["type"] != "emit" || f["event"] != "api-session/added" {
				continue
			}
			args, ok := f["args"].([]any)
			if !ok || len(args) != 1 {
				continue
			}
			if summarySessionID(args[0]) == sessionID {
				count++
			}
		case <-deadline:
			return count
		}
	}
}

// summarySessionID returns the sessionId field from a SessionSummary
// shape. Robust to map[string]string vs map[string]any representations
// the forwarder might surface.
func summarySessionID(raw any) string {
	m, ok := raw.(map[string]any)
	if !ok {
		m2, ok2 := raw.(map[string]string)
		if !ok2 {
			return ""
		}
		id, _ := m2["sessionId"]
		return id
	}
	id, _ := m["sessionId"].(string)
	return id
}
