package agentloop

import (
	"context"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/llm/llm"
)

// slowAbortAdapter holds its first call until canceled, then keeps the
// aborting turn alive until releaseAbort closes — the window in which a
// user sends again right after Stop. Later calls answer at once.
type slowAbortAdapter struct {
	mu           sync.Mutex
	calls        int
	entered      chan struct{}
	releaseAbort chan struct{}
}

func (s *slowAbortAdapter) Stream(ctx context.Context, _ llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if first {
		close(s.entered)
		<-ctx.Done()
		<-s.releaseAbort
		return llm.NewLlmError(llm.CodeProvider, "aborted")
	}
	return textTurn(yield, "ok")
}

func (s *slowAbortAdapter) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func turnEndKinds(a agent.Agent) []string {
	var out []string
	for _, ev := range a.Session().Events() {
		if ev.Type == "turn/end" {
			r, _ := ev.Data.(map[string]any)["reason"].(map[string]any)
			k, _ := r["kind"].(string)
			out = append(out, k)
		}
	}
	return out
}

// A message sent while the running turn is aborting cannot join it; its
// wake is latched and replayed when the aborted turn ends (dsh
// wakeRequested). Before, the message sat in the inbox until some later
// wake, so "send right after Stop" never ran.
func TestWakeDuringAbortReplays(t *testing.T) {
	for _, via := range []string{"send", "steer"} {
		t.Run(via, func(t *testing.T) {
			ad := &slowAbortAdapter{entered: make(chan struct{}), releaseAbort: make(chan struct{})}
			ctx := boot(t, ad)
			reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "latch_" + via, Provider: "test", Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Send(llm.NewUserMessage("first")); err != nil {
				t.Fatal(err)
			}
			<-ad.entered
			if err := a.(*ReactLoopAgent).CancelKeepInbox(); err != nil {
				t.Fatal(err)
			}
			second := llm.NewUserMessage("second")
			if via == "send" {
				err = a.Send(second)
			} else {
				err = a.(*ReactLoopAgent).Steer(second)
			}
			if err != nil {
				t.Fatal(err)
			}
			close(ad.releaseAbort)
			select {
			case <-a.WhenIdle():
			case <-time.After(10 * time.Second):
				t.Fatal("agent never settled")
			}
			kinds := turnEndKinds(a)
			if len(kinds) != 2 || kinds[0] != TurnReasonCancelled || kinds[1] != TurnReasonCompleted {
				t.Fatalf("turn/end kinds = %v, want [%s %s]", kinds, TurnReasonCancelled, TurnReasonCompleted)
			}
			if !findUserMessageByText(t, a.Session(), "second") || ad.Calls() != 2 {
				t.Fatalf("second message not run (calls=%d)", ad.Calls())
			}
		})
	}
}

// A cancel that clears the inbox also drops the latched wake: nothing runs.
func TestCancelClearsLatchedWake(t *testing.T) {
	ad := &slowAbortAdapter{entered: make(chan struct{}), releaseAbort: make(chan struct{})}
	ctx := boot(t, ad)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "latch_clear", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("first")); err != nil {
		t.Fatal(err)
	}
	<-ad.entered
	_ = a.(*ReactLoopAgent).CancelKeepInbox()
	_ = a.Send(llm.NewUserMessage("second"))
	_ = a.(*ReactLoopAgent).Cancel()
	close(ad.releaseAbort)
	<-a.WhenIdle()
	time.Sleep(100 * time.Millisecond)
	if kinds := turnEndKinds(a); len(kinds) != 1 || ad.Calls() != 1 {
		t.Fatalf("turn/end kinds = %v, calls = %d; want one canceled turn", kinds, ad.Calls())
	}
}

// A wake sent during maintenance replays once maintenance ends (dsh
// runMaintenance latch).
func TestWakeDuringMaintenanceReplays(t *testing.T) {
	ctx := boot(t, &scriptAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	a, err := reg.Create(ctx, agent.CreateAgentOptions{ID: "latch_maint", Provider: "test", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_, _ = a.RunMaintenance(func(context.Context) (bool, error) { <-hold; return true, nil })
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	if err := a.Send(llm.NewUserMessage("during maintenance")); err != nil {
		t.Fatal(err)
	}
	if len(turnEndKinds(a)) != 0 {
		t.Fatal("a turn ran during maintenance")
	}
	close(hold)
	<-done
	deadline := time.Now().Add(10 * time.Second)
	for len(turnEndKinds(a)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	<-a.WhenIdle()
	if !findUserMessageByText(t, a.Session(), "during maintenance") {
		t.Fatalf("latched wake did not replay; turn/end kinds = %v", turnEndKinds(a))
	}
}
