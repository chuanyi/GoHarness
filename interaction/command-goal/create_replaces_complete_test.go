// End-to-end regression tests for /goal's same-session create/edit
// behavior, written from the slash-command boundary the user
// actually sees. These tests guard two recently-fixed bugs:
//
//	Bug A (create-after-complete): before the fix, command-goal's
//	  create() rejected any non-nil prev.Current with the unhelpful
//	  "/goal: a goal already exists" error — even when the current
//	  goal was already in phase=complete (and the ui-goal bar
//	  therefore no longer painted it). The user had to /goal clear
//	  first. dsh parity (packages/goal/command-goal/src/index.ts:143-153)
//	  only blocks active, never complete.
//
//	Bug A-side (edit-on-complete): before the fix, edit on a
//	  complete goal bubbled the fold's GoalErrInvalidPhase back to
//	  the user. dsh short-circuits to create() so /goal edit
//	  <text> works the same whether or not the prior goal is still
//	  active. packages/goal/command-goal/src/index.ts:154-160.
//
// Note: these tests deliberately exercise the slash command only —
// the wire controller's path is covered separately by
// TestService_CreateReplacesCompleteGoal in
// host/typert/controllers/goal-controller.
package commandgoal_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/interaction/command-goal"
	commands "go-harness/interaction/commands"
	"go-harness/llm/llm"
)

// TestCommandGoal_CreateReplacesCompleteGoal — after the model marks
// the current goal complete (we simulate that with a direct complete
// goal/change event), the next /goal <text> must REPLACE the goal with
// a fresh ID/revision 1 instead of erroring "already exists". Without
// the fix, the user has to /goal clear first, which the model-driven
// complete flow makes impossible to remember.
func TestCommandGoal_CreateReplacesCompleteGoal(t *testing.T) {
	root, store, _, a := bootCommandGoal(t)

	// 1. /goal first  — lands a revision 1 active snapshot.
	first := mustExecute(t, root, store, "/goal first")
	if !strings.Contains(first.Result.Text, "created") {
		t.Fatalf("first /goal result text = %q, want contains 'created'", first.Result.Text)
	}
	firstID, firstRev := readCurrent(t, store, a)
	if firstRev != 1 {
		t.Fatalf("after first /goal: revision = %d, want 1", firstRev)
	}

	// 2. Simulate the model completing the goal: append a complete
	//    goal/change event at revision 2. The fold layer accepts
	//    (active -> complete is a valid transition); the projection
	//    cell surfaces the complete snapshot.
	appendCompleteEvent(t, store, a, firstID, firstRev)
	if cur := mustCurrent(t, store, a); cur.Goal.Phase != goal.GoalPhaseComplete {
		t.Fatalf("after complete event: phase = %q, want complete", cur.Goal.Phase)
	}

	// 3. /goal second — bug-1 case. Must succeed and mint a fresh
	//    ID at revision 1.
	second := mustExecute(t, root, store, "/goal second")
	if second.Result.Kind == commands.ResultError {
		t.Fatalf("create-after-complete returned error: %s", second.Result.Text)
	}
	if !strings.Contains(second.Result.Text, "created") {
		t.Fatalf("create-after-complete text = %q, want contains 'created'", second.Result.Text)
	}
	secondID, secondRev := readCurrent(t, store, a)
	if secondID == firstID {
		t.Fatalf("replaced goal kept old id %q; want a fresh id", firstID)
	}
	if secondRev != 1 {
		t.Fatalf("replaced goal revision = %d, want 1", secondRev)
	}
	if cur := mustCurrent(t, store, a); cur.Goal.Phase != goal.GoalPhaseActive {
		t.Fatalf("after replace: phase = %q, want active", cur.Goal.Phase)
	}
}

// TestCommandGoal_CreateAfterActiveGoalRejected — dsh parity boundary
// in the opposite direction: when the current goal is still active,
// /goal <text> must error with a phase-aware message. Without this
// the dsh-style replace would let users silently clobber a
// still-running goal.
func TestCommandGoal_CreateAfterActiveGoalRejected(t *testing.T) {
	root, store, _, _ := bootCommandGoal(t)
	mustExecute(t, root, store, "/goal first")
	second := mustExecute(t, root, store, "/goal second")
	if second.Result.Kind != commands.ResultError {
		t.Fatalf("create-after-active returned success text = %q, want error", second.Result.Text)
	}
	// dsh: "A goal is already ${phase}. Use /goal edit <objective> or
	// /goal clear before replacing it." Verify both the phase label
	// and the "edit" hint surface in the error.
	if !strings.Contains(second.Result.Text, "active") {
		t.Errorf("error text missing phase: %q", second.Result.Text)
	}
	if !strings.Contains(second.Result.Text, "edit") {
		t.Errorf("error text missing 'edit' hint: %q", second.Result.Text)
	}
}

// TestCommandGoal_EditOnCompleteBecomesCreate — dsh parity for
// /goal edit <text> on a complete current goal: the command must
// short-circuit to create, minting a fresh ID at revision 1 instead
// of bubbling the fold's GoalErrInvalidPhase. Without this the
// user-facing grammar is brittle — /goal edit works on active
// goals but fails on complete ones with a low-level error.
func TestCommandGoal_EditOnCompleteBecomesCreate(t *testing.T) {
	root, store, _, a := bootCommandGoal(t)
	mustExecute(t, root, store, "/goal first")
	firstID, firstRev := readCurrent(t, store, a)
	if firstRev != 1 {
		t.Fatalf("after first /goal: revision = %d, want 1", firstRev)
	}
	appendCompleteEvent(t, store, a, firstID, firstRev)
	if cur := mustCurrent(t, store, a); cur.Goal.Phase != goal.GoalPhaseComplete {
		t.Fatalf("after complete event: phase = %q, want complete", cur.Goal.Phase)
	}
	// /goal edit second on a complete goal → behaves as /goal second.
	edit := mustExecute(t, root, store, "/goal edit second")
	if edit.Result.Kind == commands.ResultError {
		t.Fatalf("edit-on-complete returned error: %s", edit.Result.Text)
	}
	secondID, secondRev := readCurrent(t, store, a)
	if secondID == firstID {
		t.Fatalf("edit-on-complete kept the old id %q; want a fresh id", firstID)
	}
	if secondRev != 1 {
		t.Fatalf("edit-on-complete revision = %d, want 1", secondRev)
	}
}

// --- helpers ---

// bootCommandGoal wires the smallest viable cordis ctx for the
// /goal command: session store, command runtime, agent registry
// with a stubAgent, goal runtime, and the command-goal plugin.
func bootCommandGoal(t *testing.T) (*cordis.Context, *session.Store, *goal.Runtime, *stubAgent) {
	t.Helper()
	ctx := cordis.New()
	mount := func(name string, p *cordis.Plugin) {
		t.Helper()
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatalf("mount %s: %v", name, err)
		}
	}
	mount("session", session.Plugin())
	mount("sessionproj", sessionproj.Plugin())
	mount("agent", agent.Plugin())
	mount("commands", commands.Plugin())

	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		t.Fatal("sessions not provided")
	}
	store.Prepare("cmd_goal_sess", session.PrepareOptions{})

	actx := ctx.IsolateShared("agents", "cmd_goal_sess")
	sess, _ := store.Get("cmd_goal_sess")
	a := &stubAgent{id: "cmd_goal_sess", ctx: actx, sess: sess, status: "idle"}

	registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		t.Fatal("agents not provided")
	}
	registry.SetFactory(stubFactory{agent: a})
	if _, err := registry.Create(ctx, agent.CreateAgentOptions{
		ID: "cmd_goal_sess", Provider: "test", Model: "m",
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	gr := goal.NewRuntime()
	if _, err := ctx.Provide("goalRuntime", gr, nil); err != nil {
		t.Fatalf("provide goalRuntime: %v", err)
	}
	if _, err := ctx.Plugin(commandgoal.Plugin(), nil); err != nil {
		t.Fatalf("mount command-goal: %v", err)
	}
	return ctx, store, gr, a
}

// mustExecute runs the slash command through the runtime. The
// command-goal plugin's apply mounted against the root ctx provides
// the "commands" service there; we look it up there. cordis.GetAs
// is scope-keyed, not parent-walking, so the agent-isolate ctx
// cannot see services provided in the root unless that ctx walks
// its parent chain (the gocordis Get implementation does walk via
// scopeID, but only for the scope key, not the impls map lookup).
func mustExecute(t *testing.T, root *cordis.Context, store *session.Store, line string) *commands.CommandExecution {
	t.Helper()
	rt, ok := cordis.GetAs[*commands.Runtime](root, commands.ServiceName)
	if !ok {
		t.Fatal("commands runtime not in root ctx")
	}
	// Find the live session via store — agent.id == session.id by
	// construction (the test agent wires to a specific session id).
	sessID := "cmd_goal_sess"
	sess, _ := store.Get(sessID)
	if sess == nil {
		t.Fatalf("session %q missing", sessID)
	}
	exec, err := rt.Execute(sess, line)
	if err != nil {
		t.Fatalf("Execute(%q): %v", line, err)
	}
	if exec == nil {
		t.Fatalf("Execute(%q) returned nil exec", line)
	}
	return exec
}

// appendCompleteEvent appends a synthetic complete goal/change event
// at the next revision, simulating the model having called
// update_goal complete. The fold's strict gate requires
// active -> complete, and the current cell still says active+armed,
// so this lands cleanly. We fold the session log directly in
// assertions; the projection cell's async drive is not required.
func appendCompleteEvent(t *testing.T, store *session.Store, a *stubAgent, firstID goal.GoalId, firstRev int) {
	t.Helper()
	sess, _ := store.Get(a.Session().ID())
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpComplete,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: firstID, Revision: firstRev + 1},
			Objective:     "first",
			Phase:         goal.GoalPhaseComplete,
			MaxGoalRounds: goal.DefaultMaxGoalRounds,
		},
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
}

// readCurrent reads the current goal ref by folding the session log.
func readCurrent(t *testing.T, store *session.Store, a *stubAgent) (goal.GoalId, int) {
	t.Helper()
	cur := mustCurrent(t, store, a)
	return cur.Goal.Ref.ID, cur.Goal.Ref.Revision
}

// mustCurrent folds the session log directly so assertions do not
// depend on the projection cell's async drive.
func mustCurrent(t *testing.T, _ *session.Store, a *stubAgent) *goal.GoalProjection {
	t.Helper()
	sess := a.Session()
	var state goal.GoalProjectionState
	for _, ev := range sess.Events() {
		state = goal.Apply(state, ev)
		if state.Failure != "" {
			t.Fatalf("fold failure: %s", state.Failure)
		}
	}
	if state.Current == nil {
		t.Fatal("no current goal in session log")
	}
	return state.Current
}

// --- agent stubs ---

// stubAgent is a minimal Agent. The command-goal handler only
// consults Session() and emits the goal/changed event through
// the agent's cordis context. We don't drive a real turn here.
type stubAgent struct {
	id     string
	ctx    *cordis.Context
	sess   *session.Session
	mu     sync.Mutex
	status string
}

func (c *stubAgent) ID() string                        { return c.id }
func (c *stubAgent) Ctx() *cordis.Context              { return c.ctx }
func (c *stubAgent) Session() *session.Session         { return c.sess }
func (c *stubAgent) Options() agent.CreateAgentOptions { return agent.CreateAgentOptions{} }
func (c *stubAgent) Selection() *agent.ModelSelectionRef {
	return nil
}
func (c *stubAgent) Status() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}
func (c *stubAgent) Send(llm.Message) error     { return nil }
func (c *stubAgent) Followup(llm.Message) error { return nil }
func (c *stubAgent) Cancel() error              { return nil }
func (c *stubAgent) CancelWithCause(agent.AgentCancelCause) error {
	return nil
}
func (c *stubAgent) CancelKeepInbox() error { return nil }
func (c *stubAgent) CancelKeepInboxWithCause(agent.AgentCancelCause) error {
	return nil
}
func (c *stubAgent) WhenIdle() <-chan struct{}   { return make(chan struct{}) }
func (c *stubAgent) RemoveInboxItem(string) bool { return false }
func (c *stubAgent) EditInboxItem(string, []llm.ContentBlock) bool {
	return false
}
func (c *stubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

// stubFactory satisfies agent.AgentFactory by always returning the
// stubAgent for CreateAgent and failing Resume.
type stubFactory struct {
	agent *stubAgent
}

func (s stubFactory) CreateAgent(actx *cordis.Context, opts agent.CreateAgentOptions) (agent.Agent, error) {
	return s.agent, nil
}
func (s stubFactory) Resume(actx *cordis.Context, id string) (agent.Agent, error) {
	return nil, fmt.Errorf("agent: resume not implemented in test")
}
