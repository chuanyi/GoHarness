package agentloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

// scriptAdapter / boot / textTurn / toolTurn live in testsupport.go so
// cross-package integration tests (e.g.
// host/typert/controllers/session-controller/bridge_test.go) can reuse
// the same boot harness. The package-internal aliases `scriptAdapter`
// and `boot` keep the original callsites compiling unchanged.

func eventTypes(t *testing.T, s *session.Session) []string {
	t.Helper()
	var out []string
	for _, ev := range s.Events() {
		out = append(out, ev.Type)
	}
	return out
}

func TestFullTurnWithToolCall(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	sp, _ := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
	if _, err := sp.Section("base", "你是一个助手。"); err != nil {
		t.Fatal(err)
	}

	a, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID:       "agent_1",
		Provider: "test",
		Model:    "m",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: user asks to add a todo; script call 1 → todo.add tool call,
	// call 2 (after tool result) → final text.
	if err = a.Send(llm.NewUserMessage("帮我加待办：写周报")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if a.Status() != "idle" {
		t.Fatalf("status = %s, want idle", a.Status())
	}

	// The durable log must contain the exact dsh event vocabulary. Chunk
	// counts depend on the adapter script, so consecutive assistant/chunk
	// events collapse to one entry in the semantic sequence.
	types := eventTypes(t, a.Session())
	var got []string
	for _, ty := range types {
		if ty == "assistant/chunk" && len(got) > 0 && got[len(got)-1] == "assistant/chunk" {
			continue
		}
		got = append(got, ty)
	}
	wantSemantic := []string{
		// dsh parity: user/message logging is deferred to runStep so the
		// pre-step waterfall can fence rejected messages out of the log
		// entirely (the goal-round-driver's reserve fence uses this).
		// step/start therefore precedes user/message. Step 2 has no
		// newly-claimed batch (no steer happened between the two steps
		// in this fixture), so it carries no user/message.
		//
		// system/message is the dsh canonical carrier for the system prompt
		// (packages/core/agent-loop/src/agent.ts:371). It is emitted
		// right before every request/header so the request/header wire
		// shape stays clean for the front-end canonical-envelope
		// validator (dsh surface.ts:149 rejects header.system on
		// request/header). The contextBreakdown fold reads from it.
		// See llm/token-meter/projection_breakdown.go.
		//
		// Bug B fix (plan-mode system-prompt thrash, 2026-09-14): the
		// step 2 system/message is intentionally absent because
		// SystemPromptProjection dedups identical renders — the head
		// node already carries the rendered text from step 1 and the
		// projection returns no commit. The FE inspectSystemPrompt fold
		// therefore never accumulates stale system-message entries.
		//
		// request/context (dsh route metadata) follows the first header only:
		// the second request uses the same provider / model / window.
		//
		// Durable inbox (dsh inbox.ts): the Send records one
		// agent/inbox/spliced insertion, and the turn's first step claims
		// it with a second splice (the removal) before step/start.
		"agent/inbox/spliced",
		"turn/start",
		"agent/inbox/spliced",
		"step/start", "user/message", "system/message", "request/header", "request/context", "assistant/chunk", "assistant/message",
		"tool/call", "todo/write", "tool/result", "step/end",
		"step/start", "request/header", "assistant/chunk", "assistant/message", "step/end",
		"turn/end",
	}
	if strings.Join(got, ",") != strings.Join(wantSemantic, ",") {
		t.Fatalf("session event sequence:\n got %v\nwant %v", got, wantSemantic)
	}

	// The todo tool must have actually run — verify by calling todo_write
	// with the same whole-list payload the mock emitted; the fold must see
	// the prior todo/write snapshot.
	toolls, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	res, err := toolls.Execute(tools.ExecutionInput{
		CallID: "c", Name: "todo_write",
		Arguments: map[string]any{
			"todos": []any{map[string]any{"content": "verify", "status": "pending"}},
		},
		Session: a.Session(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("todo_write after turn = %+v", res)
	}

	// The surface must fold to 4 messages: user, assistant(tool-call),
	// tool-result, assistant(final).
	surface := a.Session().Surface()
	if len(surface) != 4 {
		t.Fatalf("surface has %d messages, want 4", len(surface))
	}
	if surface[3].Content[0].Text != "完成。" {
		t.Fatalf("final assistant text: %+v", surface[3])
	}

	// Turn 2: queued while running arrives at the next turn; send directly.
	if err := a.Send(llm.NewUserMessage("还有什么？")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	types = eventTypes(t, a.Session())
	turns := 0
	for _, ty := range types {
		if ty == "turn/start" {
			turns++
		}
	}
	if turns != 2 {
		t.Fatalf("turn count = %d, want 2", turns)
	}
}

func TestModelFailureFailsTurnAndFiresAgentError(t *testing.T) {
	ctx := boot(t, &scriptAdapter{FailOn: 1})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	errSeen := 0
	if _, err := cordis.OnWithOptions(ctx, agent.AgentError, cordis.ListenerOptions{Global: true}, func(p agent.ErrorPayload) {
		if p.AgentID == "agent_1" {
			errSeen++
		}
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if errSeen != 1 {
		t.Fatalf("agent/error fired %d times, want 1", errSeen)
	}
	// turn/end reason must be error.
	var turnEnd []map[string]any
	for _, ev := range a.Session().Events() {
		if ev.Type == "turn/end" {
			turnEnd = append(turnEnd, ev.Data.(map[string]any))
		}
	}
	if len(turnEnd) != 1 || turnEnd[0]["reason"].(map[string]any)["kind"] != TurnReasonError {
		t.Fatalf("turn/end: %+v", turnEnd)
	}
}

func TestSendWhileRunningQueuesInbox(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	// Two sends back-to-back: the first starts the turn; the second queues.
	if err := a.Send(llm.NewUserMessage("第一条")); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("第二条")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	// Both messages were claimed (possibly in one or two turns), and every
	// claimed message is logged.
	users := 0
	for _, ev := range a.Session().Events() {
		if ev.Type == "user/message" {
			users++
		}
	}
	if users != 2 {
		t.Fatalf("user/message count = %d, want 2", users)
	}
}

// TestStepCounterResetsPerTurn 回归：opt-in `LegacyMaxSteps` 约束单个
// 回合，累计跨回合步数不得把新回合误杀（resume 反复续跑曾触发：累计
// 步数达上限后每个新回合直接 error）。dsh parity 默认 `LegacyMaxSteps = 0`
// 不启用硬上限，本测试不依赖硬上限——10 个回合 × 1 步/回合 = 10 步累计，
// 单回合 1 步永远撞不到任何合理上限，验证 per-turn 重置不依赖硬上限本身。
func TestStepCounterResetsPerTurn(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_1", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	// turn 1 = 2 步（工具回合），turn 2..10 各 1 步 → 累计 11 步 > 上限 10。
	for range 10 {
		if err := a.Send(llm.NewUserMessage("继续")); err != nil {
			t.Fatal(err)
		}
		<-a.WhenIdle()
	}
	// 最后一个回合必须 completed 而非 error；回合内计数器回到 1。
	evs := a.Session().Events()
	last := evs[len(evs)-1]
	if last.Type != "turn/end" {
		t.Fatalf("last event = %s, want turn/end", last.Type)
	}
	if m, _ := last.Data.(map[string]any); m["reason"].(map[string]any)["kind"] != "completed" {
		t.Fatalf("last turn reason = %v, want completed", m["reason"])
	}
	la, ok := a.(*ReactLoopAgent)
	if !ok {
		t.Fatal("agent is not a ReactLoopAgent")
	}
	if la.step != 1 {
		t.Fatalf("step counter = %d after last turn, want 1 (per-turn)", la.step)
	}
}

// loopForeverAdapter always returns a tool call (never a final text answer),
// so the loop runs until the configured legacyMaxSteps hits. Used to pin
// the step-limit fallback's wire shape.
type loopForeverAdapter struct{}

func (loopForeverAdapter) Stream(_ context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	return toolTurn(yield, "call_loop", "todo_write",
		`{"todos":[{"content":"loop","status":"pending"}]}`)
}

// TestStepLimitEmitsStepLimitCode pins the wire shape of the opt-in
// legacy step-limit fallback (cordis.yml agentLoop.legacyMaxSteps > 0):
// the front-end conversation-nodes/turn-error fold reads
// reason.error.code/message; the legacy {code:"UNKNOWN",
// message:"unknown"} silently hid the step-limit cause from the user.
// This test guards against regressing to that shape. The fallback is
// off by default (dsh parity — runaway-turn protection is the
// agent/turn-stopping listener's job), so the test explicitly enables
// it via Factory.SetLegacyMaxSteps.
func TestStepLimitEmitsStepLimitCode(t *testing.T) {
	ctx := boot(t, loopForeverAdapter{})
	// Opt-in legacy fallback: off by default in dsh parity; this test
	// enables it to verify the wire shape is still produced correctly.
	f, ok := cordis.GetAs[*Factory](ctx, "agentLoop")
	if !ok {
		t.Fatal("agentLoop service missing")
	}
	f.SetLegacyMaxSteps(DefaultLegacyMaxSteps)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_step_limit", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("loop until step limit")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// The last turn-end must carry a structured error with the
	// STEP_LIMIT code (not the legacy UNKNOWN/"unknown" fallback).
	evs := a.Session().Events()
	var lastTurnEnd map[string]any
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == "turn/end" {
			d, _ := evs[i].Data.(map[string]any)
			lastTurnEnd = d
			break
		}
	}
	if lastTurnEnd == nil {
		t.Fatal("no turn/end event recorded")
	}
	reason, _ := lastTurnEnd["reason"].(map[string]any)
	if reason == nil || reason["kind"] != "error" {
		t.Fatalf("last turn-end reason = %v, want kind=error", reason)
	}
	errPayload, _ := reason["error"].(map[string]any)
	if errPayload == nil {
		t.Fatal("turn-end reason.error is missing")
	}
	if got := errPayload["code"]; got != "STEP_LIMIT" {
		t.Fatalf("turn-end reason.error.code = %v, want STEP_LIMIT", got)
	}
	msg, _ := errPayload["message"].(string)
	if !strings.Contains(msg, "exceeded") || !strings.Contains(msg, "assistant message") {
		t.Fatalf("turn-end reason.error.message = %q, want a human-readable step-limit message", msg)
	}
}

// twoStepTextAdapter returns a text-only response on every call. Used
// by the agent/turn-stopping tests to drive the loop through multiple
// steps without any tool calls (the precondition for fire-turn-stopping
// at the step boundary — dsh agent.ts:303-308).
type twoStepTextAdapter struct{ calls int }

func (s *twoStepTextAdapter) Stream(_ context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	s.calls++
	return textTurn(yield, fmt.Sprintf("response %d", s.calls))
}

// TestTurnStopping_SteerContinuesTurn pins dsh contract-regressions:319-342:
// "steer() from an agent/turn-stopping listener continues the same turn".
// After the first step's text-only response would normally close the
// turn, a turn-stopping listener calls a.Steer(msg) and the loop runs a
// second step in the same turn (dsh `target = 'next-step'`).
func TestTurnStopping_SteerContinuesTurn(t *testing.T) {
	adapt := &twoStepTextAdapter{}
	ctx := boot(t, adapt)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_turn_stopping_steer", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	steeredOnce := false
	if _, err := cordis.OnSerial(ctx, agent.TurnStoppingEvent, func(p *agent.TurnStoppingPayload) (any, error) {
		if steeredOnce {
			return nil, nil
		}
		steeredOnce = true
		// dsh test contract: agent.steer(createUserMessage({...source:{kind:'user'}}))
		steerMsg := llm.NewUserMessage("one more thing")
		fa, ok := p.Agent.(agent.FollowupAgent)
		if !ok {
			return nil, fmt.Errorf("test: agent %T does not implement FollowupAgent", p.Agent)
		}
		if err := fa.Steer(steerMsg); err != nil {
			return nil, err
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	if adapt.calls < 2 {
		t.Fatalf("adapter saw %d stream calls, want >=2 (steer should force a second step in the same turn)", adapt.calls)
	}
	// The steered message must reach the surface fold (dsh parity — Steer
	// appends to inbox and the next step claims it; the model request
	// sees it via sess.Surface()).
	surface := a.Session().Surface()
	foundSteered := false
	for _, m := range surface {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockText && strings.Contains(b.Text, "one more thing") {
				foundSteered = true
			}
		}
	}
	if !foundSteered {
		t.Fatalf("steered message 'one more thing' never reached surface; surface=%+v", surface)
	}
	// All turns in the session must end completed — the listener's
	// Steer just kept the same turn alive, no error path.
	for _, ev := range a.Session().Events() {
		if ev.Type != "turn/end" {
			continue
		}
		d, _ := ev.Data.(map[string]any)
		reason, _ := d["reason"].(map[string]any)
		if reason == nil || reason["kind"] != "completed" {
			t.Fatalf("turn-end reason = %v, want kind=completed", reason)
		}
	}
}

// TestTurnStopping_ThrowingListenerEndsWithError pins dsh
// contract-regressions:347-372: "a throwing agent/turn-stopping listener
// ends the turn with an error, loop survives". The wire code is UNKNOWN
// (dsh upstream catch-all at agent.ts:311-332 maps every non-LlmError to
// UNKNOWN — not PLUGIN, not STEP_LIMIT).
func TestTurnStopping_ThrowingListenerEndsWithError(t *testing.T) {
	adapt := &twoStepTextAdapter{}
	ctx := boot(t, adapt)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_turn_stopping_throw", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	threwOnce := false
	if _, err := cordis.OnSerial(ctx, agent.TurnStoppingEvent, func(p *agent.TurnStoppingPayload) (any, error) {
		if threwOnce {
			return nil, nil
		}
		threwOnce = true
		return nil, errors.New("broken continuation plugin")
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.Send(llm.NewUserMessage("first")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	if a.Status() != "idle" {
		t.Fatalf("agent status = %s after listener error, want idle (loop must survive)", a.Status())
	}

	// Last turn-end reason must be {kind:"error", error:{message:"broken
	// continuation plugin", code:"UNKNOWN"}} (dsh parity).
	evs := a.Session().Events()
	var lastTurnEnd map[string]any
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == "turn/end" {
			d, _ := evs[i].Data.(map[string]any)
			lastTurnEnd = d
			break
		}
	}
	if lastTurnEnd == nil {
		t.Fatal("no turn/end event recorded")
	}
	reason, _ := lastTurnEnd["reason"].(map[string]any)
	if reason == nil || reason["kind"] != "error" {
		t.Fatalf("last turn-end reason = %v, want kind=error", reason)
	}
	errPayload, _ := reason["error"].(map[string]any)
	if errPayload == nil {
		t.Fatal("turn-end reason.error is missing")
	}
	if got := errPayload["code"]; got != "UNKNOWN" {
		t.Fatalf("turn-end reason.error.code = %v, want UNKNOWN (dsh parity)", got)
	}
	if got := errPayload["message"]; got != "broken continuation plugin" {
		t.Fatalf("turn-end reason.error.message = %v, want 'broken continuation plugin'", got)
	}

	// Loop survives: a second Send completes normally.
	if err := a.Send(llm.NewUserMessage("second")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if a.Status() != "idle" {
		t.Fatalf("agent status = %s after second send, want idle", a.Status())
	}
	// 2 stream calls total: 1 for the errored turn 1 + 1 for the
	// successful turn 2 (the listener threw once and stayed silent
	// thereafter; threwOnce is per-listener-invocation).
	if adapt.calls != 2 {
		t.Fatalf("adapter saw %d stream calls after recovery, want 2 (one for the errored turn 1, one for the recovered turn 2)", adapt.calls)
	}
}

// routeRecordingAdapter records which provider each Stream call routed to,
// then plays a one-line final answer.
type routeRecordingAdapter struct{ seen []string }

func (r *routeRecordingAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	r.seen = append(r.seen, opts.Provider)
	return textTurn(yield, "ok")
}

// TestModelSelectionReroutesRequestAndLogsHeader proves the installModelSelection
// port: a per-agent ModelSelectionRef rewrites the routed provider/model on the
// agent/request waterfall, the stream reaches the selected route, and the
// durable request/header records the routed values (not the creation ones).
//
// The factory now installs the hook at construction time (see
// Factory.CreateAgent), so the test drives the same ref via a.Selection().
// The legacy two-step path (NewModelSelectionRef + InstallModelSelection) is
// still covered by the unit tests in core/agent.
func TestModelSelectionReroutesRequestAndLogsHeader(t *testing.T) {
	rec := &routeRecordingAdapter{}
	ctx := boot(t, rec) // registers rec on route "test"
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test2"}, rec); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "sel_agent", Provider: "test", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	ref := a.Selection()
	if ref == nil {
		t.Fatal("factory did not install a ModelSelectionRef on the agent")
	}
	ref.Set(agent.ModelSelection{Provider: "test2", Model: "m2", ReasoningEffort: "max"})

	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	if len(rec.seen) == 0 || rec.seen[len(rec.seen)-1] != "test2" {
		t.Fatalf("stream routed to %v; want the selected route test2", rec.seen)
	}

	p, m, e, ok := agent.FoldLastRequestConfig(a.Session())
	if !ok || p != "test2" || m != "m2" || e != "max" {
		t.Fatalf("request/header folded to %q %q %q ok=%v; want the routed selection", p, m, e, ok)
	}
}

// TestAgentSwitchModelMidSession reproduces the 2026-09 model-switch bug:
// the user creates a session with model A, then changes the default model
// to B (settings live getter), then submits a prompt — the next turn must
// route through B, not A. Before the fix the model was frozen at
// session.create time and only the ref.Set path rerouted (which session
// .selectModel uses); settings YAML edits alone (or any code path that
// only updates the live default without calling ref.Set) silently kept
// using A.
//
// The factory installs the per-agent model-selection hook at construction
// time; the session-controller upgrades the fallback to a settings-live
// getter via a.Selection().SetFallback(...). This test simulates the
// session-controller half of that wiring.
func TestAgentSwitchModelMidSession(t *testing.T) {
	rec := &routeRecordingAdapter{}
	ctx := boot(t, rec) // registers rec on route "test"
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test2"}, rec); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "switch_agent", Provider: "test", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	ref := a.Selection()
	if ref == nil {
		t.Fatal("factory did not install a ModelSelectionRef on the agent")
	}

	// Simulate session-controller's SetFallback with a mutable live getter
	// (the agentdefaultmodel CurrentSelection() call). Initial state matches
	// the creation options; flipping the variable is the equivalent of a
	// settings YAML edit landing between turns.
	liveProvider, liveModel := "test", "m1"
	ref.SetFallback(func() agent.ModelSelection {
		return agent.ModelSelection{Provider: liveProvider, Model: liveModel}
	})

	// Turn 1 — live default points at the creation options.
	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if len(rec.seen) != 1 || rec.seen[0] != "test" {
		t.Fatalf("turn 1 routed to %v; want [test]", rec.seen)
	}

	// User changes the model (settings live getter now returns test2/m2).
	liveProvider, liveModel = "test2", "m2"

	// Turn 2 — must route through the new model, not the frozen m1.
	if err := a.Send(llm.NewUserMessage("hi again")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if len(rec.seen) != 2 || rec.seen[1] != "test2" {
		t.Fatalf("turn 2 routed to %v; want test2 (the live default), not test", rec.seen)
	}

	// request/header for turn 2 carries the live default (the first
	// request/header folds to the second-most-recent, so we inspect the
	// very last one).
	last, _, _, ok := agent.FoldLastRequestConfig(a.Session())
	if !ok || last != "test2" {
		t.Fatalf("last request/header provider = %q ok=%v; want test2", last, ok)
	}
}

// TestAgentInstallModelSelection_GatedByAgentID locks the cross-session
// isolation that protects the model-selection listener from the
// "every-agent-listener-fires-every-other-agent-runStep" tree-wide bug
// (memory go-harness-dispatch-fix-attempts-failed-2026-09-17 + the
// 2026-09-22 installModelSelection closure-rebind regression). Without
// the per-agent ID gate, the LAST listener to register overwrites the
// request of every other live agent — so a freshly-picked model on
// Session A silently reverts to Session B's selection when both are
// alive. Each listener must mutate only the request whose Agent matches
// its own registration.
func TestAgentInstallModelSelection_GatedByAgentID(t *testing.T) {
	rec := &routeRecordingAdapter{}
	ctx := boot(t, rec) // registers rec on route "test"
	llmrt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	if _, err := llmrt.RegisterAdapter([]string{"test2"}, rec); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	// Two agents alive concurrently, each with its own selection.
	a1, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "iso_a", Provider: "test", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if ref := a1.Selection(); ref != nil {
		ref.Set(agent.ModelSelection{Provider: "test2", Model: "m2"})
	}

	a2, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "iso_b", Provider: "test", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	// a2 picks the OPPOSITE model from a1. With the bug, a1's listener
	// (registered earlier) fires for a2's runStep too and overwrites a2's
	// request to test2/m2. The fix gates by agent ID.
	if ref := a2.Selection(); ref != nil {
		ref.Set(agent.ModelSelection{Provider: "test", Model: "m1"})
	}

	if err := a2.Send(llm.NewUserMessage("hi from B")); err != nil {
		t.Fatal(err)
	}
	<-a2.WhenIdle()

	// a2's request/header must reflect a2's pick (test/m1), not a1's (test2/m2).
	if len(rec.seen) == 0 {
		t.Fatal("no stream recorded")
	}
	if got := rec.seen[len(rec.seen)-1]; got != "test" {
		t.Fatalf("a2 routed to %q; want \"test\" (a2's own selection); a1's listener must not have rewritten a2's request", got)
	}
	last, _, _, ok := agent.FoldLastRequestConfig(a2.Session())
	if !ok || last != "test" {
		t.Fatalf("a2 last request/header = %q ok=%v; want \"test\"", last, ok)
	}

	// Sanity: a1's pick is still honored when a1 actually runs.
	if err := a1.Send(llm.NewUserMessage("hi from A")); err != nil {
		t.Fatal(err)
	}
	<-a1.WhenIdle()
	if got := rec.seen[len(rec.seen)-1]; got != "test2" {
		t.Fatalf("a1 routed to %q; want \"test2\" (a1's own selection)", got)
	}
}

// turnStoppingRecorder is a TurnStoppingHook that appends a marker event,
// as workspace-changes appends workspace/changes.
type turnStoppingRecorder struct {
	store *session.Store
	calls []int
}

func (r *turnStoppingRecorder) TurnStopping(_ context.Context, sessionID string, turn int) {
	r.calls = append(r.calls, turn)
	if sess, ok := r.store.Get(sessionID); ok {
		sess.Append("test/turn-stopping-hook", map[string]any{"turn": turn})
	}
}

// TestTurnStoppingHookRunsBeforeTurnEnd: the lock-free hook (dsh
// workspace-changes' async agent/turn-stopping listener) runs once per
// stopping turn, may append to the log without deadlocking, and its event
// lands before turn/end.
func TestTurnStoppingHookRunsBeforeTurnEnd(t *testing.T) {
	ctx := boot(t, &twoStepTextAdapter{})
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	hook := &turnStoppingRecorder{store: store}
	if _, err := ctx.Provide(agent.TurnStoppingHookService, agent.TurnStoppingHook(hook), nil); err != nil {
		t.Fatal(err)
	}
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "agent_turn_stopping_hook", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("go")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	if len(hook.calls) != 1 || hook.calls[0] != 1 {
		t.Fatalf("hook calls = %v, want [1]", hook.calls)
	}
	var order []string
	for _, ev := range a.Session().Events() {
		if ev.Type == "test/turn-stopping-hook" || ev.Type == "turn/end" {
			order = append(order, ev.Type)
		}
	}
	if len(order) != 2 || order[0] != "test/turn-stopping-hook" || order[1] != "turn/end" {
		t.Fatalf("event order = %v", order)
	}
}
