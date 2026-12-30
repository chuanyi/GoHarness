package goalrounddriver

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/llm/llm"
)

// TestGoalChangedTriggersCheckpoint is the regression test for the
// "driver never wakes up on /goal" bug. Before Phase 3b-δ-3 hotfix
// the driver had no listener for goal/changed: every mutator site
// (command-goal / tool-goal / goal-controller RPCs) updated the
// projection and runtime activation, but nothing ever called
// requestDrive, so drive() never ran and the agent never received
// the synthetic goal-round Followup. The fix adds a single
// goal/changed listener that flips NeedsCheckpoint=true and calls
// requestDrive — pinning both halves of the contract here prevents
// a future regression that drops the listener without raising an
// alarm.
//
// We assert on the listener side-effects (NeedsCheckpoint + the
// eventually-completed Followup) rather than spying on
// requestDrive, so the test stays honest about the production
// trigger path.
func TestGoalChangedTriggersCheckpoint(t *testing.T) {
	ctx, store, projections, registry, _, capture := bootGoalChangedHarness(t)

	// Seed the session log with a single goal/change event so the
	// projection cell has an active goal. By the time EmitGoalChanged
	// fires, session-projection has synchronously driven the unit
	// (see session-projection/registry.go drive()), so the driver
	// sees a current active goal in currentGoal() without any extra
	// pump.
	sess, ok := store.Get("sess_goal")
	if !ok {
		t.Fatal("seeded session missing")
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpCreate,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: "g_listener", Revision: 1},
			Objective:     "fix the listener",
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: 4,
		},
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))

	runtime := goal.NewRuntime()
	runtime.Set(sess.ID(), goal.ActivationArmed)

	d := NewDriver(ctx, NewStateMap(), runtime, projections, registry, store)
	registerListeners(d, ctx)

	st := d.states.GetOrCreate(sess.ID(), capture)
	if st.NeedsCheckpoint {
		t.Fatalf("init: NeedsCheckpoint already true")
	}

	// Fire goal/changed exactly the way command-goal/tool-goal/
	// goal-controller Service do after appending a goal/change event.
	// EmitGoalChanged is synchronous through cordis (cordis
	// EmitScoped dispatches listeners in the caller's goroutine),
	// so by the time the call returns the listener's side-effects
	// have already landed.
	goal.EmitGoalChanged(capture, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal: &goal.GoalView{
			Snapshot:      meta.Goal,
			RoundsStarted: 0,
			CreatedAt:     now,
			UpdatedAt:     now,
			Activation:    goal.ActivationArmed,
		},
	})

	if !st.NeedsCheckpoint {
		t.Fatalf("after goal/changed: NeedsCheckpoint still false (listener not wired?)")
	}
	if !st.Requested {
		t.Fatalf("after goal/changed: Requested still false (requestDrive not called?)")
	}

	// Drive runs on a worker goroutine; wait briefly for the
	// Followup to land in the agent's queue. We don't fail on a
	// missed Followup here because the unit-level guarantee is
	// the listener side-effects above; the Followup end-to-end is
	// covered by the harness-level integration tests.
	deadline := waitFor(t, func() bool { return len(capture.followups) >= 1 }, 2)
	if !deadline {
		t.Fatalf("driver never enqueued goal-round Followup after goal/changed")
	}
	fu := capture.followups[0]
	if fu.Source.Kind != llm.SourceUser {
		t.Errorf("followup Source.Kind = %v, want SourceUser", fu.Source.Kind)
	}
	if fu.Source.Metadata["goalId"] != string(meta.Goal.Ref.ID) {
		t.Errorf("followup Source.Metadata.goalId = %v, want %s",
			fu.Source.Metadata["goalId"], meta.Goal.Ref.ID)
	}
	if v, ok := fu.Source.Metadata["revision"].(int); !ok || v != 1 {
		t.Errorf("followup Source.Metadata.revision = %v, want 1", fu.Source.Metadata["revision"])
	}
	if v, ok := fu.Source.Metadata["round"].(int); !ok || v != 1 {
		t.Errorf("followup Source.Metadata.round = %v, want 1", fu.Source.Metadata["round"])
	}
}

// TestGoalChangedOnDisarmedGoalStaysQuiet verifies the listener does
// NOT crash or enqueue when the projection has no current goal —
// the "view == nil" path in drive() is the safety net, and the
// listener must not depend on a goal being live.
func TestGoalChangedOnDisarmedGoalStaysQuiet(t *testing.T) {
	ctx, store, projections, registry, runtime, capture := bootGoalChangedHarness(t)

	d := NewDriver(ctx, NewStateMap(), runtime, projections, registry, store)
	registerListeners(d, ctx)

	sess, _ := store.Get("sess_goal")
	// No goal/change appended — projection is empty.

	goal.EmitGoalChanged(capture, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: goal.GoalOpCreate,
		Ref:       goal.GoalRef{ID: "g_nope", Revision: 1},
		Goal:      nil,
	})

	st := d.states.GetOrCreate(sess.ID(), capture)
	if !st.NeedsCheckpoint {
		t.Fatalf("NeedsCheckpoint should be true even with no current goal (driver short-circuits in drive)")
	}
	// drive() sees view == nil and returns without enqueueing.
	if got := waitFor(t, func() bool { return len(capture.followups) >= 1 }, 1); got {
		t.Fatalf("driver enqueued a Followup with no current goal: %+v", capture.followups)
	}
}

// ---- helpers ----

// captureAgent is a minimal Agent that records every Followup so the
// test can assert the driver enqueued a goal-round message. The
// other methods return zero values — the driver only ever calls
// Status/Session/Ctx/Followup on the live agent.
type captureAgent struct {
	id   string
	ctx  *cordis.Context
	sess *session.Session

	mu        sync.Mutex
	followups []llm.Message
}

func (c *captureAgent) ID() string                          { return c.id }
func (c *captureAgent) Ctx() *cordis.Context                { return c.ctx }
func (c *captureAgent) Session() *session.Session           { return c.sess }
func (c *captureAgent) Options() agent.CreateAgentOptions   { return agent.CreateAgentOptions{} }
func (c *captureAgent) Selection() *agent.ModelSelectionRef { return nil }
func (c *captureAgent) Status() string                      { return "idle" }
func (c *captureAgent) Send(llm.Message) error              { return nil }
func (c *captureAgent) Followup(msg llm.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.followups = append(c.followups, msg)
	return nil
}
func (c *captureAgent) Cancel() error                                         { return nil }
func (c *captureAgent) CancelWithCause(agent.AgentCancelCause) error          { return nil }
func (c *captureAgent) CancelKeepInbox() error                                { return nil }
func (c *captureAgent) CancelKeepInboxWithCause(agent.AgentCancelCause) error { return nil }
func (c *captureAgent) WhenIdle() <-chan struct{}                             { return make(chan struct{}) }
func (c *captureAgent) RemoveInboxItem(string) bool                           { return false }
func (c *captureAgent) EditInboxItem(string, []llm.ContentBlock) bool         { return false }
func (c *captureAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

// bootGoalChangedHarness wires the smallest viable ctx for the
// driver listener tests: a session store, a projection registry
// with the goal projection registered, an agent registry holding
// a captureAgent, and the runtime cache. We don't go through the
// goal-round-driver Plugin() because we want to assert on the
// listener directly without the disarm-all-on-load side effect.
func bootGoalChangedHarness(t *testing.T) (
	*cordis.Context,
	*session.Store,
	*sessionproj.SessionProjectionRegistry,
	*agent.AgentRegistry,
	*goal.Runtime,
	*captureAgent,
) {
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

	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		t.Fatal("sessions not provided")
	}
	projections, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		t.Fatal("sessionProjections not provided")
	}
	if _, err := projections.Register(goal.ProjectionDefinition()); err != nil {
		t.Fatalf("register goal projection: %v", err)
	}
	registry, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	if !ok {
		t.Fatal("agents not provided")
	}

	// Seed the session so the projection drive has a target before
	// the agent is created.
	store.Prepare("sess_goal", session.PrepareOptions{})

	actx := ctx.IsolateShared("agents", "sess_goal")
	seedSess, _ := store.Get("sess_goal")
	capture := &captureAgent{
		id:   "sess_goal",
		ctx:  actx,
		sess: seedSess,
	}
	registry.SetFactory(stubFactory{capture: capture})
	if _, err := registry.Create(ctx, agent.CreateAgentOptions{
		ID: "sess_goal", Provider: "test", Model: "m",
	}); err != nil {
		t.Fatalf("create capture agent: %v", err)
	}

	return ctx, store, projections, registry, goal.NewRuntime(), capture
}

// stubFactory satisfies agent.AgentFactory by always returning the
// captureAgent for CreateAgent and failing Resume (the test only
// exercises Create).
type stubFactory struct {
	capture *captureAgent
}

func (s stubFactory) CreateAgent(actx *cordis.Context, opts agent.CreateAgentOptions) (agent.Agent, error) {
	return s.capture, nil
}
func (s stubFactory) Resume(actx *cordis.Context, id string) (agent.Agent, error) {
	return nil, fmt.Errorf("agent: resume not implemented in test")
}

// waitFor polls until cond returns true or secs elapse. Returns
// whether the condition fired within the deadline. Used to bridge
// the driver worker goroutine without hardcoding a sleep that
// would flake on slow CI.
func waitFor(t *testing.T, cond func() bool, secs int) bool {
	t.Helper()
	deadline := time.Now().Add(time.Duration(secs) * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}
