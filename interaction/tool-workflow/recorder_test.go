package toolworkflow

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"go-harness/core/session"
	wf "go-harness/core/workflow"
	"go-harness/util/losslessjson"
	"gocordis/cordis"
)

func TestRecorderFinishDuringAgentEnd(t *testing.T) {
	ctx := cordis.New()
	s := session.NewStore(ctx).Prepare("parent", session.PrepareOptions{})
	r := newRecorder()
	entered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	_, err := cordis.On(ctx, wf.AgentEnd, func(wf.AgentEndPayload) { close(entered); <-release })
	if err != nil {
		t.Fatal(err)
	}
	installRecorderListeners(ctx, r)
	info := wf.WorkflowRunInfo{ID: "run"}
	r.recordStart(s, runStartData{RunID: "run"})
	cordis.Emit(ctx, wf.AgentStart, wf.AgentStartPayload{Info: info})
	go func() { cordis.Emit(ctx, wf.AgentEnd, wf.AgentEndPayload{Info: info}); close(returned) }()
	deadline := time.After(3 * time.Second)
	select {
	case <-entered:
	case <-deadline:
		t.Fatal("agent-end did not enter scheduler")
	}
	finished := make(chan struct{})
	go func() {
		r.recordFinish(s, runEndData{RunID: "run", StopReason: wf.StopReasonCancelled})
		close(finished)
	}()
	// The old recorder commits run-end before blocking on dispatch.
	// A scheduler-first recorder instead waits before log admission.
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if strings.Contains(string(buf[:n]), "(*recorder).recordFinish(") && (len(s.Events()) == 3 || strings.Contains(string(buf[:n]), "(*sched).Lock(")) {
			break
		}
		select {
		case <-deadline:
			close(release)
			t.Fatal("finish never reached dispatch")
		default:
			runtime.Gosched()
		}
	}
	close(release)
	for _, ch := range []chan struct{}{returned, finished} {
		select {
		case <-ch:
		case <-deadline:
			t.Fatal("AgentEnd and recordFinish blocked each other")
		}
	}
	checkLog(t, s, "run-start", "agent-start", "agent-end", "run-end")
	_ = ctx.Dispose()
}

func checkLog(t *testing.T, s *session.Session, want ...string) {
	t.Helper()
	events := s.Events()
	if len(events) != len(want) {
		t.Fatalf("want %v, got %+v", want, events)
	}
	for i, e := range events {
		if e.Type != "tool-workflow/"+want[i] {
			t.Fatalf("event %d: %s, want %s", i, e.Type, want[i])
		}
	}
}

func TestRecorderLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		count  int
		first  wf.WorkflowAgentOutcome
		cancel bool
	}{
		{"single", 1, "", false}, {"parallel", 3, "", false}, {"stopAll", 3, "", true},
		{"partial", 3, wf.AgentOutcomeCompleted, true}, {"failedThenStop", 3, wf.AgentOutcomeFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := cordis.New()
			defer ctx.Dispose()
			s := session.NewStore(ctx).Prepare("parent", session.PrepareOptions{})
			r := newRecorder()
			installRecorderListeners(ctx, r)
			info := wf.WorkflowRunInfo{ID: "run"}
			r.recordStart(s, runStartData{RunID: "run"})
			start := func(seq int) {
				cordis.Emit(ctx, wf.AgentStart, wf.AgentStartPayload{Info: info, Agent: wf.WorkflowAgentInfo{Seq: seq}})
			}
			end := func(seq int, out wf.WorkflowAgentOutcome) {
				cordis.Emit(ctx, wf.AgentEnd, wf.AgentEndPayload{Info: info, Agent: wf.WorkflowAgentEndInfo{Seq: seq, Outcome: out}})
			}
			want := []string{"run-start"}
			for i := range tc.count {
				start(i)
				start(i)
				want = append(want, "agent-start")
			}
			reason := wf.StopReasonCompleted
			if tc.cancel {
				reason = wf.StopReasonCancelled
			}
			finish := func() { r.recordFinish(s, runEndData{RunID: "run", StopReason: reason}) }
			if tc.first != "" {
				end(0, tc.first)
				end(0, wf.AgentOutcomeFailed)
			}
			gate, done := make(chan struct{}), make(chan struct{}, tc.count)
			for i := range tc.count {
				go func() {
					<-gate
					if tc.cancel {
						finish()
					} else {
						end(i, wf.AgentOutcomeCompleted)
					}
					done <- struct{}{}
				}()
			}
			close(gate)
			deadline := time.After(3 * time.Second)
			for range tc.count {
				select {
				case <-done:
				case <-deadline:
					t.Fatal("concurrent notifications blocked")
				}
				want = append(want, "agent-end")
			}
			finish()
			start(99)
			end(0, wf.AgentOutcomeCompleted)
			checkLog(t, s, append(want, "run-end")...)
			seen := map[int]bool{}
			for _, ev := range s.Events()[1+tc.count : 1+2*tc.count] {
				data := ev.Data.(map[string]any)
				seq, ok := losslessjson.Int(data["seq"])
				if !ok || seq < 0 || int(seq) >= tc.count || seen[int(seq)] {
					t.Fatalf("invalid end: %v", data)
				}
				seen[int(seq)] = true
				expected := wf.AgentOutcomeCompleted
				if tc.cancel {
					expected = wf.AgentOutcomeCancelled
				}
				if seq == 0 && tc.first != "" {
					expected = tc.first
				}
				if data["outcome"] != string(expected) {
					t.Fatalf("want %s, got %v", expected, data)
				}
			}
			if len(r.active) != 0 {
				t.Fatal("retained run")
			}
		})
	}
}

func TestRecorderDisposedDuringFinish(t *testing.T) {
	ctx := cordis.New()
	defer ctx.Dispose()
	store := session.NewStore(ctx)
	s := store.Prepare("parent", session.PrepareOptions{})
	r := newRecorder()
	installRecorderListeners(ctx, r)
	r.recordStart(s, runStartData{RunID: "run"})
	cordis.Emit(ctx, wf.AgentStart, wf.AgentStartPayload{Info: wf.WorkflowRunInfo{ID: "run"}})
	_, err := cordis.On(ctx, session.SessionEvent, func(p session.EventPayload) {
		if p.Event.Type == "tool-workflow/agent-end" {
			store.Dispose(s.ID())
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	r.recordFinish(s, runEndData{RunID: "run", StopReason: wf.StopReasonCancelled})
	r.recordFinish(s, runEndData{RunID: "run"})
	checkLog(t, s, "run-start", "agent-start", "agent-end")
	if len(r.active) != 0 {
		t.Fatal("disposed run retained")
	}
}
