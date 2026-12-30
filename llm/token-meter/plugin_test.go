// Wire + behavior tests for token-meter.
package tokenmeter_test

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/llm/llm"
	tokenmeter "go-harness/llm/token-meter"
	"go-harness/util/losslessjson"
)

// mountAll wires session + session-projection + token-meter into a
// fresh cordis context and returns the registry + store handles.
func mountAll(t *testing.T) (*cordis.Context, *session.Store, *sessionproj.SessionProjectionRegistry) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	if _, err := ctx.Plugin(sessionproj.Plugin(), nil); err != nil {
		t.Fatalf("mount session-projection: %v", err)
	}
	if _, err := ctx.Plugin(tokenmeter.Plugin(), nil); err != nil {
		t.Fatalf("mount token-meter: %v", err)
	}
	registry, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		t.Fatal("registry not provided")
	}
	return ctx, store, registry
}

// usageChunkPayload builds the data payload of an `assistant/chunk`
// event carrying a usage report.
func usageChunkPayload(turn, step int, usage llm.TokenUsage) any {
	chunk := map[string]any{
		"type":  string(llm.ChunkUsage),
		"usage": usage,
	}
	return map[string]any{
		"turn":  turn,
		"step":  step,
		"chunk": chunk,
	}
}

// usageMessagePayload builds the data payload of an `assistant/message`
// event carrying a usage report (dsh assistant/message data shape).
func usageMessagePayload(turn, step int, msg llm.Message, usage *llm.TokenUsage) any {
	data := map[string]any{
		"turn":    turn,
		"step":    step,
		"message": msg,
	}
	if usage != nil {
		data["usage"] = usage
	}
	return data
}

// TestEstimateMessageBasic verifies the fixed heuristic.
func TestEstimateMessageBasic(t *testing.T) {
	msg := llm.Message{
		ID:   "m1",
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.NewTextBlock("hello world"), // 11 chars → ceil(11/4)=3 + 4 = 7
		},
	}
	got := tokenmeter.EstimateMessage(msg)
	if want := 3 + tokenmeter.BlockOverhead + tokenmeter.RoleOverhead; got != want {
		t.Errorf("EstimateMessage: want %d, got %d", want, got)
	}
}

// TestEstimateSystemTokensEmpty verifies zero for empty system.
func TestEstimateSystemTokensEmpty(t *testing.T) {
	if got := tokenmeter.EstimateSystemTokens(""); got != 0 {
		t.Errorf("empty system: want 0, got %d", got)
	}
}

// TestEstimateToolsTokensEmpty verifies zero for empty tools.
func TestEstimateToolsTokensEmpty(t *testing.T) {
	if got := tokenmeter.EstimateToolsTokens(nil); got != 0 {
		t.Errorf("nil tools: want 0, got %d", got)
	}
	if got := tokenmeter.EstimateToolsTokens([]llm.ToolSchema{}); got != 0 {
		t.Errorf("empty tools: want 0, got %d", got)
	}
}

// TestPluginNamePinned pins the cordis plugin name.
func TestPluginNamePinned(t *testing.T) {
	if tokenmeter.PluginName != "token-meter" {
		t.Fatalf("PluginName drift: %q", tokenmeter.PluginName)
	}
}

// TestTokenUsageCumulativeFolding: chunk + message with same step
// should NOT double-count.
func TestTokenUsageCumulativeFolding(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	usage := llm.TokenUsage{
		InputTokens:     100,
		OutputTokens:    50,
		CacheReadTokens: 20,
	}
	// Chunk sample (early): 100/50/20
	sess.Append("assistant/chunk", usageChunkPayload(0, 0, usage))
	// Assistant message with the SAME usage — should NOT add another 100/50/20.
	msg := llm.Message{ID: "m1", Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.NewTextBlock("hi")}}
	sess.Append("assistant/message", usageMessagePayload(0, 0, msg, &usage))

	snap := reg.Snapshot(sess, []string{"tokenUsage"})
	v, ok := snap.Values["tokenUsage"].(tokenmeter.TokenUsageBuckets)
	if !ok {
		t.Fatalf("tokenUsage value missing or wrong type: %T (snap=%+v)", snap.Values["tokenUsage"], snap)
	}
	if v.UncachedInputTokens != 100 || v.OutputTokens != 50 || v.CacheReadTokens != 20 {
		t.Errorf("cumulative: want 100/50/20, got %+v", v)
	}
}

// TestTokenUsageReplacesStepUpdates: a second sample for the same
// step with different numbers replaces (not adds).
func TestTokenUsageReplacesStepUpdates(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	// Early chunk sample: 100/50
	sess.Append("assistant/chunk", usageChunkPayload(0, 0, llm.TokenUsage{InputTokens: 100, OutputTokens: 50}))
	// Finalized message with HIGHER numbers: 150/70 — the 50/20
	// delta is what should land (not 150/70 added to 100/50).
	final := llm.TokenUsage{InputTokens: 150, OutputTokens: 70}
	msg := llm.Message{ID: "m1", Role: llm.RoleAssistant}
	sess.Append("assistant/message", usageMessagePayload(0, 0, msg, &final))

	snap := reg.Snapshot(sess, []string{"tokenUsage"})
	v := snap.Values["tokenUsage"].(tokenmeter.TokenUsageBuckets)
	if v.UncachedInputTokens != 150 || v.OutputTokens != 70 {
		t.Errorf("replace-same-step: want 150/70, got %+v", v)
	}
}

// TestTokenUsageAccumulatesAcrossSteps: separate steps each contribute.
func TestTokenUsageAccumulatesAcrossSteps(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	// Step 0
	sess.Append("assistant/chunk", usageChunkPayload(0, 0, llm.TokenUsage{InputTokens: 100, OutputTokens: 50}))
	// Step 1
	sess.Append("assistant/chunk", usageChunkPayload(0, 1, llm.TokenUsage{InputTokens: 200, OutputTokens: 80}))

	snap := reg.Snapshot(sess, []string{"tokenUsage"})
	v := snap.Values["tokenUsage"].(tokenmeter.TokenUsageBuckets)
	if v.UncachedInputTokens != 300 || v.OutputTokens != 130 {
		t.Errorf("cumulative across steps: want 300/130, got %+v", v)
	}
}

// TestContextBreakdownFoldsRequestHeader verifies system + tools update
// on each new envelope.
//
// Since the 2026-09 request-header-system fix, `request/header` no longer
// carries `header.system` — dsh surface.ts:149 rejects it. The system
// prompt rides on a sibling `system/message` event (the dsh canonical
// carrier — packages/core/agent-loop/src/agent.ts:371; see
// core/agent-loop/loop.go producer). This test mirrors that split so a
// future regression on either side surfaces here.
func TestContextBreakdownFoldsRequestHeader(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	// system/message first (system prompt lives here, not on
	// request/header). Wire shape: dsh canonical envelope, see
	// web-frontend/snapshots/session/system-prompt-in-history/
	// session.v3.jsonl and session-format-v2-to-v3/src/payload.ts:226-241.
	// 29 chars → ceil(29/4)=8 + 4 = 12 systemTokens.
	sess.Append("system/message", map[string]any{
		"turn": 1, "step": 1,
		"message": llm.NewSystemMessage("You are a helpful assistant."),
	})
	// request/header with config + tools only (no system field)
	sess.Append("request/header", map[string]any{
		"header": map[string]any{
			"tools": []any{
				map[string]any{"name": "foo", "description": "do a thing"},
			},
		},
	})

	snap := reg.Snapshot(sess, []string{"contextBreakdown"})
	v, ok := snap.Values["contextBreakdown"].(tokenmeter.ContextBreakdownView)
	if !ok {
		t.Fatalf("contextBreakdown value missing or wrong type: %T", snap.Values["contextBreakdown"])
	}
	if v.SystemTokens == 0 {
		t.Errorf("systemTokens should be non-zero after system/message")
	}
	if v.ToolsTokens == 0 {
		t.Errorf("toolsTokens should be non-zero after request/header")
	}
}

// TestContextBreakdownMessageTokensAccumulates verifies messageTokens
// grows with each surface-eligible event.
func TestContextBreakdownMessageTokensAccumulates(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	// Append a header first so subsequent events see system+tools set.
	sess.Append("request/header", map[string]any{"header": map[string]any{}})

	// One user message: 12 chars + 4 + 4 = 20.
	// The event data is the message itself (dsh user/message shape).
	sess.Append("user/message", llm.Message{
		ID:      "u1",
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.NewTextBlock("hello world")},
	})

	snap := reg.Snapshot(sess, []string{"contextBreakdown"})
	v := snap.Values["contextBreakdown"].(tokenmeter.ContextBreakdownView)
	if v.MessageTokens == 0 {
		t.Errorf("messageTokens: want >0, got %d", v.MessageTokens)
	}
	// Now append another user message; total should grow.
	before := v.MessageTokens
	// The event data is the message itself (dsh user/message shape).
	sess.Append("user/message", llm.Message{
		ID:      "u2",
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.NewTextBlock("second message")},
	})
	snap2 := reg.Snapshot(sess, []string{"contextBreakdown"})
	v2 := snap2.Values["contextBreakdown"].(tokenmeter.ContextBreakdownView)
	if v2.MessageTokens <= before {
		t.Errorf("messageTokens should grow: before=%d after=%d", before, v2.MessageTokens)
	}
}

// TestContextBreakdownReplacePreservesMessageTokens verifies a
// surfaceOp:replace event preserves the running total (dsh parity).
func TestContextBreakdownReplacePreservesMessageTokens(t *testing.T) {
	_, store, reg := mountAll(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("request/header", map[string]any{"header": map[string]any{}})
	sess.Append("user/message", map[string]any{
		"message": llm.Message{
			ID:      "u1",
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.NewTextBlock("hi")},
		},
	})
	t.Logf("surface nodes after first user/message: %v", sess.SurfaceNodes())
	_ = sess.SurfaceNodes // keep import live
	beforeSnap := reg.Snapshot(sess, []string{"contextBreakdown"})
	before := beforeSnap.Values["contextBreakdown"].(tokenmeter.ContextBreakdownView).MessageTokens

	// Emit a replace over the user message at seq 1 (surface node);
	// without a shadow-price claim, messageTokens must NOT change.
	replaceData := losslessjson.MustUnmarshal([]byte(`{"message":{"id":"u1","role":"user","content":[{"type":"text","text":"."}]}}`))
	if _, err := sess.AppendSurface("user/message", replaceData, session.SurfaceOp{Replace: true, Start: 1, End: 1}, []int64{1}); err != nil {
		t.Fatalf("AppendSurface: %v", err)
	}

	afterSnap := reg.Snapshot(sess, []string{"contextBreakdown"})
	after := afterSnap.Values["contextBreakdown"].(tokenmeter.ContextBreakdownView).MessageTokens
	if after != before {
		t.Errorf("replace should preserve messageTokens: before=%d after=%d", before, after)
	}
}
