package agentloop

import (
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// projectInbox folds a session log through the inbox projection definition
// exactly as the registry drive does and returns the wire view.
func projectInbox(t *testing.T, events []session.Event) map[string]any {
	t.Helper()
	def := InboxProjectionDefinition()
	state := def.Init(session.Header{})
	for _, ev := range events {
		state = def.Apply(state, ev)
	}
	view, ok := def.View(state).(map[string]any)
	if !ok {
		t.Fatalf("inbox view type = %T", def.View(state))
	}
	return view
}

func pendingTexts(t *testing.T, view map[string]any, target string) []string {
	t.Helper()
	msgs, ok := view[target].([]llm.Message)
	if !ok {
		t.Fatalf("view[%s] type = %T", target, view[target])
	}
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, textOf(m))
	}
	return out
}

func waitCalls(t *testing.T, adapter *runawayGuardAdapter, n int32) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for adapter.calls.Load() < n && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if adapter.calls.Load() < n {
		t.Fatalf("model calls = %d, want >= %d", adapter.calls.Load(), n)
	}
}

// TestInboxDurableQueueProjection: follow-ups queued behind a running turn
// are recorded as agent/inbox/spliced events, so the browser's `inbox`
// projection lists them under next-turn (0.1.7 queue rows). Each follow-up
// then opens its own turn (dsh claim: one next-turn message per turn) and
// the projection drains to empty. Before the durable inbox, Go recorded
// nothing — the projection did not exist and the queue UI stayed empty —
// and batched every queued follow-up into one turn.
func TestInboxDurableQueueProjection(t *testing.T) {
	adapter := &runawayGuardAdapter{release: make(chan struct{})}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "inbox_q", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("first")); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, adapter, 1)
	for _, text := range []string{"second", "third"} {
		if err := a.Send(llm.NewUserMessage(text)); err != nil {
			t.Fatal(err)
		}
	}
	view := projectInbox(t, a.Session().Events())
	if got := pendingTexts(t, view, InboxNextTurn); len(got) != 2 || got[0] != "second" || got[1] != "third" {
		t.Fatalf("queued next-turn = %v, want [second third]", got)
	}
	if got := pendingTexts(t, view, InboxNextStep); len(got) != 0 {
		t.Fatalf("next-step = %v, want empty", got)
	}
	close(adapter.release)
	<-a.WhenIdle()

	turns := 0
	for _, ev := range a.Session().Events() {
		if ev.Type == "turn/start" {
			turns++
		}
	}
	if turns != 3 || adapter.calls.Load() != 3 {
		t.Fatalf("turns = %d, model calls = %d; want 3 each (one turn per follow-up)", turns, adapter.calls.Load())
	}
	view = projectInbox(t, a.Session().Events())
	if n := len(pendingTexts(t, view, InboxNextTurn)) + len(pendingTexts(t, view, InboxNextStep)); n != 0 {
		t.Fatalf("projection still lists %d pending messages after every turn claimed", n)
	}
}

// TestInboxRebuiltOnResume: pending input survives an agent replacement —
// a new agent over the same session rebuilds both lists from the recorded
// splices (dsh durable inbox) and does not wake on its own.
func TestInboxRebuiltOnResume(t *testing.T) {
	adapter := &runawayGuardAdapter{release: make(chan struct{})}
	ctx := boot(t, adapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "inbox_resume", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("running")); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, adapter, 1)
	queued := llm.NewUserMessage("queued")
	if err := a.Send(queued); err != nil {
		t.Fatal(err)
	}
	removed := llm.NewUserMessage("removed")
	if err := a.Send(removed); err != nil {
		t.Fatal(err)
	}
	if !a.RemoveInboxItem(removed.ID) {
		t.Fatal("remove queued item")
	}
	if !a.EditInboxItem(queued.ID, []llm.ContentBlock{llm.NewTextBlock("queued (edited)")}) {
		t.Fatal("edit queued item")
	}

	resumed := NewReactLoopAgent(ctx, a.Session(), nil, nil, nil, agent.CreateAgentOptions{ID: "inbox_resume"})
	got := resumed.InboxSnapshot()
	if len(got) != 1 || got[0].ID != queued.ID || textOf(got[0]) != "queued (edited)" {
		t.Fatalf("resumed inbox = %+v, want the edited queued message only", got)
	}
	if resumed.Status() != "idle" {
		t.Fatalf("resumed status = %s, want idle (no self-wake)", resumed.Status())
	}
	close(adapter.release)
	<-a.WhenIdle()
}

// TestCancelIdleDoesNotParkNextTurn: a cancel that reaches an idle agent
// has no activity to abort (dsh). Go used to park the NEXT turn, so the
// user's following prompt ended canceled without running.
func TestCancelIdleDoesNotParkNextTurn(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "inbox_idle_cancel", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CancelKeepInboxWithCause(agent.AgentCancelCause{Kind: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("after stop")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()
	users := 0
	for _, ev := range a.Session().Events() {
		if ev.Type == "user/message" {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("user/message count = %d, want 1 (the prompt after an idle stop must run)", users)
	}
}

// TestCancelClearsInboxKeepInboxRetains: dsh cancel without keepInbox
// durably clears pending input; session.cancel (keepInbox) ends the turn
// but keeps the queue pending for the user.
func TestCancelClearsInboxKeepInboxRetains(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keep     bool
		wantLeft int
	}{
		{"keepInbox", true, 1},
		{"clear", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &runawayGuardAdapter{release: make(chan struct{})}
			ctx := boot(t, adapter)
			reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "inbox_cancel_" + tc.name, Provider: "test", Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Send(llm.NewUserMessage("running")); err != nil {
				t.Fatal(err)
			}
			waitCalls(t, adapter, 1)
			if err := a.Send(llm.NewUserMessage("queued")); err != nil {
				t.Fatal(err)
			}
			if tc.keep {
				_ = a.CancelKeepInboxWithCause(agent.AgentCancelCause{Kind: "user"})
			} else {
				_ = a.CancelWithCause(agent.AgentCancelCause{Kind: "user"})
			}
			close(adapter.release)
			<-a.WhenIdle()
			view := projectInbox(t, a.Session().Events())
			if got := pendingTexts(t, view, InboxNextTurn); len(got) != tc.wantLeft {
				t.Fatalf("pending after cancel = %v, want %d", got, tc.wantLeft)
			}
			if got := len(a.(*ReactLoopAgent).InboxSnapshot()); got != tc.wantLeft {
				t.Fatalf("live inbox = %d, want %d", got, tc.wantLeft)
			}
		})
	}
}

// TestInboxSpliceValidation mirrors dsh's replay guard: out-of-range
// splices and duplicate pending ids are rejected.
func TestInboxSpliceValidation(t *testing.T) {
	m := llm.NewUserMessage("x")
	st, err := InboxState{}.applySplice(InboxSplice{Target: InboxNextTurn, Start: 0, Inserted: []llm.Message{m}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.applySplice(InboxSplice{Target: InboxNextStep, Start: 0, Inserted: []llm.Message{m}}); err == nil {
		t.Fatal("duplicate pending id accepted")
	}
	if _, err := st.applySplice(InboxSplice{Target: InboxNextTurn, Start: 0, RemovedCount: 2}); err == nil {
		t.Fatal("over-long removal accepted")
	}
	if _, err := st.applySplice(InboxSplice{Target: "later", Start: 0}); err == nil {
		t.Fatal("unknown target accepted")
	}
}
