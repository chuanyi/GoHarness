package planmode_test

// plan_dsh_parity_test.go — dsh parity tests for the plan-mode state
// machine + exit-plan-mode flow. Mirrors four cases from
// packages/plan/plan-mode/tests/plan-mode.spec.ts:
//
//   1. lines 655-691: "leaves active plan mode, cancels a pending
//      entry, and treats inactive exit as idempotent" — /plan off command
//      across idle / entering / active states
//   2. lines 907-924: "approve: records the boundary-applied switch
//      and confirms (the fold flips at the flush)" — the
//      exit_plan_mode tool with user-questions approval
//   3. lines 977-993: "an approved exit projects the next assembly
//      before the boundary and never removes the tool" — system-prompt
//      assembly after approval
//   4. lines 995-1002: "the exit flush narrates nothing — the tool
//      result is the narration" — no plugin-sourced user/message is
//      injected on the exit flush
//
// go-harness behavioral note: dsh's pre-step listener queues
// SetWithNarration calls and flushes them on the next agent/pre-step
// (the "boundary"). go-harness does NOT register the turnBoundary
// projection (yet), so hasOpenTurn always returns false, and
// SetWithNarration commits the plan/mode event immediately during
// the tool's execute call. The "before boundary" assertions in dsh
// therefore do not apply in go-harness; we verify the same
// invariants at the equivalent post-tool / post-commit instant.

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/agent-loop"
	"go-harness/core/plan-mode"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/core/user-questions"
	"go-harness/interaction/commands"
	exitplanmode "go-harness/interaction/exit-plan-mode"
	toolaskuser "go-harness/interaction/tool-ask-user"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// mountParityRig mounts the full plugin stack required for the
// dsh parity tests. Returns the root context and the plan-mode
// controller.
//
// We use the same "custom plugin" pattern for sessions and agents
// that the existing controller_test.go uses (raw ctx.Provide in a
// custom Apply, no Inject): the canonical session.Plugin() /
// agent.Plugin() add Inject lists that the cordis loader appears to
// treat as pending signals when ctx.Plugin is called directly
// rather than through the boot loader. The custom pattern avoids
// the activation race and matches what works in production tests.
func mountParityRig(t *testing.T) (*cordis.Context, *planmode.Controller) {
	t.Helper()
	ctx := cordis.New()
	mount := func(p *cordis.Plugin) {
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", p.Name, err)
		}
	}

	// Sessions: custom provider (no Inject)
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "sessions",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount sessions: %v", err)
	}
	// Agents: custom provider (no Inject)
	agentReg := agent.NewRegistry(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "agent",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("agents", agentReg, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount agent: %v", err)
	}

	// The rest of the canonical plugins. Mount order matters for
	// plugin Inject lists (plan-mode declares systemPrompt,
	// sessionProjections, commands, agents as hard dependencies).
	// plan-mode is mounted BEFORE exit-plan-mode so the tool's Apply
	// can resolve the plan-mode controller (otherwise t.planMode
	// is nil and SetWithNarration silently fails).
	mount(sessionproj.Plugin())
	mount(systemprompt.Plugin())
	mount(commands.Plugin())
	mount(llm.Plugin())
	mount(tools.Plugin())
	mount(agentloop.Plugin())
	mount(planmode.Plugin())
	mount(userquestions.Plugin())
	mount(toolaskuser.Plugin())
	mount(exitplanmode.Plugin())

	ctrl, ok := cordis.GetAs[*planmode.Controller](ctx, planmode.ServiceName)
	if !ok {
		t.Fatal("plan-mode controller not found after mount")
	}
	return ctx, ctrl
}

// autoApprove registers a waterfall answerer on user-questions/request
// that auto-approves plan-review questions and optionally returns
// keep-planning or custom feedback.
func autoApprove(
	t *testing.T,
	ctx *cordis.Context,
	selected string,
	custom string,
) *planQuestionsRecorder {
	t.Helper()
	rec := &planQuestionsRecorder{}
	dispose, err := cordis.OnWaterfall(ctx, userquestions.RequestEvent,
		func(req *userquestions.AskUserQuestionRequest, next func() (*userquestions.AskUserQuestionAnswer, error)) (*userquestions.AskUserQuestionAnswer, error) {
			ans := &userquestions.AskUserQuestionAnswer{Answers: []userquestions.AskUserQuestionAnswerItem{}}
			for _, q := range req.Questions {
				rec.Questions = append(rec.Questions, q)
				answer := userquestions.AskUserQuestionAnswerItem{ID: q.ID, Selected: []string{selected}}
				if custom != "" {
					answer.Custom = custom
				}
				ans.Answers = append(ans.Answers, answer)
			}
			return ans, nil
		})
	if err != nil {
		t.Fatalf("register answerer: %v", err)
	}
	t.Cleanup(func() { dispose() })
	return rec
}

type planQuestionsRecorder struct {
	Questions []userquestions.AskUserQuestionItem
}

// parityStubAgent is a minimal agent.Agent for the dsh parity tests.
// It does not implement the full agent loop — only the surface that
// plan-mode's controller calls (Session, Ctx, Followup, etc.).
type parityStubAgent struct {
	id   string
	sess *session.Session
	actx *cordis.Context
	opts agent.CreateAgentOptions
}

func (a *parityStubAgent) ID() string                          { return a.id }
func (a *parityStubAgent) Ctx() *cordis.Context                { return a.actx }
func (a *parityStubAgent) Session() *session.Session           { return a.sess }
func (a *parityStubAgent) Options() agent.CreateAgentOptions   { return a.opts }
func (a *parityStubAgent) Selection() *agent.ModelSelectionRef { return nil }
func (a *parityStubAgent) Status() string                      { return "idle" }
func (a *parityStubAgent) Send(llm.Message) error              { return nil }
func (a *parityStubAgent) Followup(llm.Message) error          { return nil }
func (a *parityStubAgent) Cancel() error                       { return nil }
func (a *parityStubAgent) CancelWithCause(agent.AgentCancelCause) error {
	return nil
}
func (a *parityStubAgent) CancelKeepInbox() error { return nil }
func (a *parityStubAgent) CancelKeepInboxWithCause(agent.AgentCancelCause) error {
	return nil
}
func (a *parityStubAgent) WhenIdle() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (a *parityStubAgent) RemoveInboxItem(string) bool                   { return false }
func (a *parityStubAgent) EditInboxItem(string, []llm.ContentBlock) bool { return false }
func (a *parityStubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

// Inject / Steer must exist on the stub so the controller's cast to
// agent.FollowupAgent succeeds and the wire-shape parity holds.
func (a *parityStubAgent) Inject(llm.Message) error { return nil }
func (a *parityStubAgent) Steer(llm.Message) error  { return nil }

// SetOverlays is part of the FollowupAgent surface; ignored in tests.
func (a *parityStubAgent) SetOverlays(agent.Overlays) error { return nil }

// registerAgentInRegistry mutates the AgentRegistry's private `agents`
// map via reflect+unsafe to add a stub agent. This is a test-only
// hack because the registry has no public Add/Register method and
// the exit-plan-mode tool looks up the calling agent by ID. In
// production, agents are added via AgentRegistry.Create which runs
// the agent factory. Tests don't have a factory set, so we bypass.
func registerAgentInRegistry(reg *agent.AgentRegistry, id string, a agent.Agent) {
	v := reflect.ValueOf(reg).Elem().FieldByName("agents")
	// reflect can't set unexported fields through the value's
	// SetMapIndex alone; unsafe.Pointer dance is needed.
	ptr := unsafe.Pointer(v.UnsafeAddr())
	mapVal := reflect.NewAt(reflect.TypeOf(map[string]agent.Agent{}), ptr).Elem()
	mapVal.SetMapIndex(reflect.ValueOf(id), reflect.ValueOf(a))
}

// TestDshParity_PlanOffCommandCases mirrors dsh plan-mode.spec.ts
// lines 655-691 ("leaves active plan mode, cancels a pending
// entry, and treats inactive exit as idempotent"). The /plan off
// command has three branches by controller state:
//
//   - inactive: SetNoop → "Plan mode is already inactive."
//   - active + no open turn (go-harness today): SetCommitted
//     → "Plan mode off." (dsh has "Leaving plan mode (applies from
//     the next step)." only when hasOpenTurn=true; that path is
//     guarded by turnBoundary which go-harness does not register.)
//   - active + open turn (dsh): SetQueued → "Leaving plan mode
//     (applies from the next step)." — not exercised in go-harness
//     because hasOpenTurn=false short-circuits the controller to
//     the no-open-turn path.
//
// We verify the two applicable branches and document the dsh path
// we cannot exercise.
func TestDshParity_PlanOffCommandCases(t *testing.T) {
	ctx, ctrl := mountParityRig(t)
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	cmds, _ := cordis.GetAs[*commands.Runtime](ctx, "commands")

	makeAgent := func(id string) (agent.Agent, *session.Session) {
		sess := store.PrepareWithSeed(id, session.PrepareOptions{}, 0)
		a := &parityStubAgent{id: id, sess: sess, actx: ctx, opts: agent.CreateAgentOptions{}}
		ctrl.SetAgentResolver(func(s string) agent.Agent {
			if s == id {
				return a
			}
			return nil
		})
		return a, sess
	}

	// Case 1: /plan off on a session that was never in plan mode.
	{
		inactive, inactiveSess := makeAgent("inactive-plan-command")
		exec, err := cmds.Execute(inactiveSess, "/plan off")
		if err != nil {
			t.Fatalf("inactive /plan off failed: %v", err)
		}
		if exec == nil {
			t.Fatal("inactive /plan off returned nil execution")
		}
		if exec.Result.Kind != commands.ResultSuccess {
			t.Fatalf("inactive result kind = %v, want success", exec.Result.Kind)
		}
		if exec.Result.Text != "Plan mode is already inactive." {
			t.Fatalf("inactive text = %q, want %q", exec.Result.Text, "Plan mode is already inactive.")
		}
		active, pending := ctrl.Get(inactive)
		if active || pending != nil {
			t.Fatalf("inactive state = (active=%v, pending=%v), want (false, nil)", active, *pending)
		}
	}

	// Case 2: /plan off on a session that is currently in plan mode.
	// (dsh with open turn: SetQueued; go-harness without turnBoundary:
	// SetCommitted immediately.)
	{
		active, sess := makeAgent("active-plan-command")
		// Enter plan mode directly via the controller so we don't rely
		// on the slash command parsing.
		if out := ctrl.Set(active, true); out != planmode.SetCommitted {
			t.Fatalf("Set(true) = %s, want committed", out)
		}
		// Inject was nil in ctrl, so no narration was appended.
		exec, err := cmds.Execute(sess, "/plan off")
		if err != nil {
			t.Fatalf("active /plan off failed: %v", err)
		}
		if exec == nil {
			t.Fatal("active /plan off returned nil execution")
		}
		// go-harness path: hasOpenTurn=false → Set(false) commits
		// immediately, returns SetCommitted → handler text is
		// "Plan mode off." (not the dsh "Leaving plan mode (applies
		// from the next step)." which only fires when SetQueued).
		wantText := "Plan mode off."
		if exec.Result.Text != wantText {
			t.Fatalf("active /plan off text = %q, want %q (go-harness: hasOpenTurn=false → immediate commit; dsh path with openTurn covered by turnBoundary test gap)", exec.Result.Text, wantText)
		}
		// plan/mode {active:false} should be appended immediately.
		planEvents := countPlanModeEvents(sess)
		if planEvents != 2 {
			t.Fatalf("active plan/mode event count = %d, want 2 (enter + immediate exit)", planEvents)
		}
	}
}

// TestDshParity_ApproveFlipsPlanProjection mirrors dsh plan-mode.spec.ts
// lines 907-924 ("approve: records the boundary-applied switch and
// confirms"). Drives the exit_plan_mode tool with the user-questions
// ask auto-approved, then asserts:
//
//   - tool result value = {approved: true}
//   - tool result content = the rendered "Plan approved" text
//   - fold state has flipped (the chip-hiding value)
//   - the ask frame carried the correct options ['Approve', 'Keep
//     planning'] and detail = the plan markdown
//
// dsh's "boundary-applied" pre-state (fold stays true until the
// pre-step listener fires) does not apply in go-harness because
// hasOpenTurn=false commits the plan/mode event immediately. We
// verify the same final invariants as dsh does post-boundary.
func TestDshParity_ApproveFlipsPlanProjection(t *testing.T) {
	ctx, ctrl := mountParityRig(t)
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	agentReg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolrt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	projections, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	_ = ctrl

	sess := store.PrepareWithSeed("plan-approve-bug", session.PrepareOptions{}, 0)
	a := &parityStubAgent{id: "plan-approve-bug", sess: sess, actx: ctx, opts: agent.CreateAgentOptions{}}
	registerAgentInRegistry(agentReg, a.ID(), a)
	ctrl.SetAgentResolver(func(string) agent.Agent { return a })
	ctrl.SetInject(func(agent.FollowupAgent, llm.Message) error { return nil })

	// 1. Enter plan mode
	if out := ctrl.Set(a, true); out != planmode.SetCommitted {
		t.Fatalf("Set(true) = %s, want committed", out)
	}
	// Verify plan mode is actually active per the projection
	preActive, prePending := ctrl.Get(a)
	if !preActive || prePending != nil {
		t.Fatalf("after Set(true): active=%v pending=%v, want (true, nil)", preActive, *prePending)
	}

	// 2. Register auto-approver for the plan-review ask
	rec := autoApprove(t, ctx, planmode.ApproveLabel, "")

	// 3. Look up the tool definition and call execute directly
	td, ok := toolrt.Get(planmode.ExitPlanModeToolName)
	if !ok {
		t.Fatalf("exit_plan_mode tool not registered")
	}
	const planMarkdown = "# The plan\n\ndo things"
	args := losslessjsonMust(map[string]any{"plan": planMarkdown})
	rc := tools.RunContext{AgentID: a.ID(), Session: sess, Signal: context.Background()}
	result, err := td.Execute(context.Background(), args, rc)
	if err != nil {
		t.Fatalf("exit_plan_mode execute failed: %v", err)
	}
	if result == nil {
		t.Fatal("exit_plan_mode result is nil")
	}
	// Tool returned {approved: true} and the rendered text content
	if m, ok := result.(map[string]any); !ok {
		t.Fatalf("exit_plan_mode result type = %T, want map[string]any", result)
	} else if m["approved"] != true {
		t.Fatalf("exit_plan_mode result.approved = %v, want true", m["approved"])
	}
	// Tool result content (rendered): "Plan approved — plan mode
	// exited; carry out the plan starting with your next step."
	rendered, err := td.Render(nil, result)
	if err != nil {
		t.Fatalf("exit_plan_mode Render failed: %v", err)
	}
	if len(rendered) != 1 || rendered[0].Type != "text" || rendered[0].Text != "Plan approved — plan mode exited; carry out the plan starting with your next step." {
		t.Fatalf("exit_plan_mode rendered = %+v, want single text block with approval message", rendered)
	}

	// 4. dsh parity: the ask was actually published with the right
	//    options and detail. We verify via the recorder.
	if len(rec.Questions) != 1 {
		t.Fatalf("ask count = %d, want 1", len(rec.Questions))
	}
	q := rec.Questions[0]
	if q.ID != planmode.PlanReviewID {
		t.Fatalf("ask id = %q, want %q", q.ID, planmode.PlanReviewID)
	}
	if q.Detail != planMarkdown {
		t.Fatalf("ask detail = %q, want %q", q.Detail, planMarkdown)
	}
	if len(q.Options) != 2 || q.Options[0].Label != planmode.ApproveLabel || q.Options[1].Label != planmode.KeepPlanningLabel {
		t.Fatalf("ask options = %+v, want [Approve, Keep planning]", q.Options)
	}

	// 5. Fold state has flipped to active=false, pending=false
	st, _ := projections.StateOf(sess, planmode.ProjectionKey).(planmode.PlanUnitState)
	view := planmode.View(st)
	if view.Active || view.Pending {
		t.Fatalf("plan view = %+v, want active=false pending=false (chip should hide)", view)
	}

	// 6. plan/mode event count: exactly 2 (enter + exit)
	if got := countPlanModeEvents(sess); got != 2 {
		t.Fatalf("plan/mode event count = %d, want 2", got)
	}
}

// TestDshParity_ApprovedExitKeepsToolAndDropsPlanPolicy mirrors dsh
// plan-mode.spec.ts lines 977-993 ("an approved exit projects the
// next assembly before the boundary and never removes the tool").
// After the exit_plan_mode tool is approved, the system-prompt
// assembly must:
//
//   - still include exit_plan_mode in the tool catalog (the tool
//     must not be removed from the tool list when plan mode exits;
//     dsh enforces this so the model can call exit_plan_mode again
//     in subsequent turns without re-registering the tool)
//   - drop the plan:policy section (plan mode is no longer active,
//     so the system prompt must not show plan-mode policy)
//
// dsh's "before the boundary" assertion in this test (fold still
// true, plan:policy empty because pending=false overrides logged)
// does not apply in go-harness because we commit immediately and
// pending is never set; we verify the same final state that dsh
// asserts post-boundary.
func TestDshParity_ApprovedExitKeepsToolAndDropsPlanPolicy(t *testing.T) {
	ctx, ctrl := mountParityRig(t)
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	agentReg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolrt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	sp, _ := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
	projections, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)

	sess := store.PrepareWithSeed("plan-exit-assembly", session.PrepareOptions{}, 0)
	a := &parityStubAgent{id: "plan-exit-assembly", sess: sess, actx: ctx, opts: agent.CreateAgentOptions{}}
	registerAgentInRegistry(agentReg, a.ID(), a)
	ctrl.SetAgentResolver(func(string) agent.Agent { return a })
	ctrl.SetInject(func(agent.FollowupAgent, llm.Message) error { return nil })

	// 1. Enter plan mode
	if out := ctrl.Set(a, true); out != planmode.SetCommitted {
		t.Fatalf("Set(true) = %s, want committed", out)
	}

	// 2. While plan mode is active:
	//    - exit_plan_mode is in the tool catalog
	//    - the assembled system prompt contains the plan:policy text
	preTools := toolNamesFromList(toolrt.List())
	if !contains(preTools, planmode.ExitPlanModeToolName) {
		t.Fatalf("pre-exit tool catalog missing %q (have: %v)", planmode.ExitPlanModeToolName, preTools)
	}
	preText, err := sp.AssembleFor(a.ID())
	if err != nil {
		t.Fatalf("pre-exit assemble: %v", err)
	}
	if !strings.Contains(preText, planmode.PlanExitPrompt) {
		t.Fatalf("pre-exit system prompt does not contain plan:policy text (plan mode should be active): %q", preText)
	}

	// 3. Approve exit_plan_mode
	autoApprove(t, ctx, planmode.ApproveLabel, "")
	td, ok := toolrt.Get(planmode.ExitPlanModeToolName)
	if !ok {
		t.Fatalf("exit_plan_mode tool not registered")
	}
	args := losslessjsonMust(map[string]any{"plan": "# The plan\n\ndo things"})
	rc := tools.RunContext{AgentID: a.ID(), Session: sess, Signal: context.Background()}
	if _, err := td.Execute(context.Background(), args, rc); err != nil {
		t.Fatalf("exit_plan_mode execute: %v", err)
	}

	// 4. Post-exit: fold flipped, exit_plan_mode still in tool list,
	//    plan:policy text is now empty (the empty-string filter in
	//    AssembleFor drops it from the prompt without affecting tools).
	st, _ := projections.StateOf(sess, planmode.ProjectionKey).(planmode.PlanUnitState)
	view := planmode.View(st)
	if view.Active || view.Pending {
		t.Fatalf("post-exit view = %+v, want active=false pending=false", view)
	}

	postTools := toolNamesFromList(toolrt.List())
	if !contains(postTools, planmode.ExitPlanModeToolName) {
		t.Fatalf("post-exit tool catalog must still include %q (tool is stable across plan-mode transitions)", planmode.ExitPlanModeToolName)
	}
	postText, err := sp.AssembleFor(a.ID())
	if err != nil {
		t.Fatalf("post-exit assemble: %v", err)
	}
	if strings.Contains(postText, planmode.PlanExitPrompt) {
		t.Fatalf("post-exit system prompt still contains plan:policy text (plan mode is off): %q", postText)
	}

	// dsh also asserts postExit.tools === preAssembly.tools (byte-equal).
	// We do a structural check: same set of tool names.
	if !stringSetsEqual(preTools, postTools) {
		t.Fatalf("post-exit tool set = %v, want equal to pre-exit %v", postTools, preTools)
	}
}

// TestDshParity_ExitFlushNarratesNothing mirrors dsh plan-mode.spec.ts
// lines 995-1002 ("the exit flush narrates nothing — the tool
// result is the narration"). After the exit_plan_mode tool is
// approved, no plugin-sourced user/message is appended to the
// session log. dsh's `noticeTexts` helper counts user/message events
// with source.kind='plugin'. The SetWithNarration(false, false) path
// in the go-harness controller appends plan/mode but no narration
// user/message, matching dsh's intent.
func TestDshParity_ExitFlushNarratesNothing(t *testing.T) {
	ctx, ctrl := mountParityRig(t)
	store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	agentReg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	toolrt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	projections, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)

	sess := store.PrepareWithSeed("plan-no-narration", session.PrepareOptions{}, 0)
	a := &parityStubAgent{id: "plan-no-narration", sess: sess, actx: ctx, opts: agent.CreateAgentOptions{}}
	registerAgentInRegistry(agentReg, a.ID(), a)
	ctrl.SetAgentResolver(func(string) agent.Agent { return a })
	ctrl.SetInject(func(agent.FollowupAgent, llm.Message) error { return nil })

	// Mirror dsh's `header(agent.session)` — append a request/header
	// so the plan:policy section has a non-nil ActiveAtLastHeader
	// baseline. (dsh uses this to make sure the narration gating
	// logic in the controller correctly suppresses the notice when
	// target === told.)
	sess.Append("request/header", map[string]any{"header": map[string]any{}})

	// 1. Enter plan mode (with header, so ActiveAtLastHeader=true)
	if out := ctrl.Set(a, true); out != planmode.SetCommitted {
		t.Fatalf("Set(true) = %s, want committed", out)
	}
	// Now add another header so ActiveAtLastHeader reflects the
	// current "plan mode active" snapshot — matches dsh's sequence.
	sess.Append("request/header", map[string]any{"header": map[string]any{}})

	// 2. Approve exit_plan_mode
	autoApprove(t, ctx, planmode.ApproveLabel, "")
	td, _ := toolrt.Get(planmode.ExitPlanModeToolName)
	args := losslessjsonMust(map[string]any{"plan": "# The plan\n\ndo things"})
	rc := tools.RunContext{AgentID: a.ID(), Session: sess, Signal: context.Background()}
	if _, err := td.Execute(context.Background(), args, rc); err != nil {
		t.Fatalf("exit_plan_mode execute: %v", err)
	}

	// 3. Fold flipped
	st, _ := projections.StateOf(sess, planmode.ProjectionKey).(planmode.PlanUnitState)
	view := planmode.View(st)
	if view.Active || view.Pending {
		t.Fatalf("post-exit view = %+v, want active=false pending=false", view)
	}

	// 4. No plugin-sourced user/message was appended (the
	//    SetWithNarration(false, false) path intentionally suppresses
	//    the narration because the tool's rendered result is the
	//    narration). dsh's noticeTexts would return [].
	notices := noticeTexts(sess)
	if len(notices) != 0 {
		t.Fatalf("plugin-sourced user/message count after exit = %d, want 0 (tool result is the narration): %v", len(notices), notices)
	}

	// 5. The plan/mode event WAS appended (the fold flip is what
	//    hides the chip), so the count is 2.
	if got := countPlanModeEvents(sess); got != 2 {
		t.Fatalf("plan/mode event count = %d, want 2", got)
	}
}

// noticeTexts mirrors dsh's helper: extract the text from every
// user/message event whose source.kind is "plugin" (the plan-mode
// controller's narration tag).
func noticeTexts(sess *session.Session) []string {
	var out []string
	for _, ev := range sess.Events() {
		if ev.Type != "user/message" {
			continue
		}
		m, _ := ev.Data.(map[string]any)
		src, _ := m["source"].(map[string]any)
		kind, _ := src["kind"].(string)
		if kind != "plugin" {
			continue
		}
		out = append(out, extractMessageText(m))
	}
	return out
}

func extractMessageText(m map[string]any) string {
	content, _ := m["content"].([]any)
	var buf string
	for _, c := range content {
		cb, _ := c.(map[string]any)
		if cb["type"] == "text" {
			if t, ok := cb["text"].(string); ok {
				buf += t
			}
		}
	}
	return buf
}

func countPlanModeEvents(sess *session.Session) int {
	n := 0
	for _, ev := range sess.Events() {
		if ev.Type == "plan/mode" {
			n++
		}
	}
	return n
}

func toolNamesFromList(schemas []llm.ToolSchema) []string {
	names := make([]string, len(schemas))
	for i, s := range schemas {
		names[i] = s.Name
	}
	return names
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func stringSetsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, s := range a {
		m[s] = true
	}
	for _, s := range b {
		if !m[s] {
			return false
		}
	}
	return true
}

// losslessjsonMust unmarshals a Go map into a losslessjson.Value
// (which is just `any`; the underlying type is `map[string]any` for
// JSON objects). This is the shape the tools runtime expects:
// def.Execute(ctx, args, rc) where args is the decoded JSON value,
// not raw bytes.
func losslessjsonMust(v any) losslessjson.Value {
	b, err := losslessjson.Marshal(v)
	if err != nil {
		panic(err)
	}
	val, err := losslessjson.Unmarshal(b)
	if err != nil {
		panic(err)
	}
	return val
}
