package workflowruntime

import (
	"context"
	"testing"

	"go-harness/core/subagent"
	"go-harness/core/workflow"
)

func TestChildCancellationOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		stop         bool
		want         workflow.WorkflowAgentOutcome
	}{
		{"interrupted wait", "", true, workflow.AgentOutcomeCancelled},
		{"child aborted", subagent.StopReasonAborted, false, workflow.AgentOutcomeCancelled},
		{"aborted during stop", subagent.StopReasonAborted, true, workflow.AgentOutcomeCancelled},
		{"already failed", subagent.StopReasonError, true, workflow.AgentOutcomeFailed},
		{"already completed", subagent.StopReasonCompleted, true, workflow.AgentOutcomeCompleted},
		{"token limit", subagent.StopReasonMaxTokens, false, workflow.AgentOutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			port := &fakePort{run: func(ctx context.Context, _ AgentStartRequest) (ChildResult, error) {
				if tc.stop {
					cancel()
				}
				if tc.reason == "" {
					return ChildResult{}, ctx.Err()
				}
				return ChildResult{StopReason: tc.reason}, nil
			}}
			sink := &recordingSink{}
			result := NewExecution(ctx, Limits{}, sink, port).runChild(7, AgentStartRequest{})
			if tc.reason == "" {
				wantCode(t, result.fatal, workflow.ErrCodeCancelled)
			} else if result.fatal != nil {
				t.Fatal(result.fatal)
			}
			ends := sink.events("end")
			if len(ends) != 1 || ends[0].seq != 7 || ends[0].childID != "child-1" || ends[0].outcome != tc.want || port.disposed.Load() != 1 {
				t.Fatalf("ends=%+v disposed=%d want %s", ends, port.disposed.Load(), tc.want)
			}
		})
	}
}

func TestAwaitSettledBeforeStop(t *testing.T) {
	done := make(chan struct{})
	close(done)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := subagentHandle{run: &subagent.Run{Done: done, Result: func() subagent.Result { return subagent.Result{StopReason: subagent.StopReasonError} }}}
	got, err := h.Await(ctx)
	if err != nil || got.StopReason != subagent.StopReasonError {
		t.Fatalf("settled failure lost: %+v %v", got, err)
	}
}
