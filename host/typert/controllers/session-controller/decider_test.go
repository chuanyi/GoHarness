package sessioncontroller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	gateway "go-harness/host/typert/gateway"
	"go-harness/interaction/user-approval"
)

// TestWebApprovalDeciderAsksApprovalRequest pins the dsh 0.1.7 wire: the
// ask is the `approval/request` waterfall whose request is the approval
// payload and whose second arg is the agent id (the ui-approval panel's
// scope), answered by a bare outcome string. The old decider published
// `approval/asked` with the arguments swapped, so the panel never showed.
func TestWebApprovalDeciderAsksApprovalRequest(t *testing.T) {
	var gotEvent string
	var gotArgs []any
	decide := webApprovalDecider(func(_ context.Context, event string, args []any) (json.RawMessage, error) {
		gotEvent, gotArgs = event, args
		return json.RawMessage(`"allowed-once"`), nil
	})
	out := decide(approval.Request{
		AgentID: "s1", ToolName: "bash", CallID: "c1", Reason: "escalate sandbox to danger-full-access: why",
		DisplayReason: map[string]string{"en": "Allow", "zh": "允许"},
	})
	if out != approval.OutcomeAllowedOnce {
		t.Fatalf("outcome = %q", out)
	}
	if gotEvent != "approval/request" || len(gotArgs) != 2 || gotArgs[1] != "s1" {
		t.Fatalf("ask = %s %v", gotEvent, gotArgs)
	}
	req, _ := gotArgs[0].(map[string]any)
	if req["toolName"] != "bash" || req["callId"] != "c1" || req["reason"] == nil || req["displayReason"] == nil {
		t.Fatalf("request = %v", req)
	}
}

func TestWebApprovalDeciderOutcomes(t *testing.T) {
	cases := []struct {
		raw  string
		err  error
		want approval.Outcome
	}{
		{`"rejected"`, nil, approval.OutcomeRejected},
		{`{"outcome":"allowed-once"}`, nil, approval.OutcomeAllowedOnce},
		{`"bogus"`, nil, approval.OutcomeUnavailable},
		{``, errors.New("timed out"), approval.OutcomeUnavailable},
	}
	for _, c := range cases {
		decide := webApprovalDecider(func(context.Context, string, []any) (json.RawMessage, error) {
			return json.RawMessage(c.raw), c.err
		})
		if got := decide(approval.Request{AgentID: "s1", ToolName: "t"}); got != c.want {
			t.Errorf("%s/%v: got %q want %q", c.raw, c.err, got, c.want)
		}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	decide := webApprovalDecider(func(ctx context.Context, _ string, _ []any) (json.RawMessage, error) { return nil, ctx.Err() })
	if got := decide(approval.Request{AgentID: "s1", ToolName: "t", Signal: canceled}); got != approval.OutcomeCancelled {
		t.Fatalf("aborted ask = %q", got)
	}
}

func TestPresetAnswerScope(t *testing.T) {
	for _, raw := range []string{`{"outcome":"rejected","outcome":"allowed-once"}`, `{"agentId":"other","outcome":"allowed-once"}`, `true`, `"allowed-once" 1`} {
		if decodePresetAnswer([]byte(raw)) != approval.OutcomeUnavailable {
			t.Fatal(raw)
		}
	}
	if decodePresetAnswer([]byte(`{"outcome":"allowed-once"}`)) != approval.OutcomeAllowedOnce {
		t.Fatal("legacy answer")
	}
	f := gateway.NewEventForwarder()
	type frame struct {
		EventID, AgentID string
		Request          struct {
			CallID    string
			Arguments struct{ Preset string }
		}
	}
	frames := make(chan frame, 3)
	_, unsub, _ := f.Subscribe(func(raw json.RawMessage) error {
		var v frame
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		frames <- v
		return nil
	})
	defer unsub()
	decide := webApprovalDecider(f.PublishAsk)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := func(id string) (string, <-chan string) {
		done := make(chan string, 1)
		go func() {
			done <- decide(approval.Request{AgentID: id, ToolName: "permission_preset", CallID: "same", Arguments: map[string]any{"preset": "read-only"}, Signal: ctx})
		}()
		select {
		case v := <-frames:
			if v.AgentID != id || v.EventID == "" || v.Request.CallID != "same" || v.Request.Arguments.Preset != "read-only" {
				t.Fatalf("%+v", v)
			}
			return v.EventID, done
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return "", nil
		}
	}
	allow := func(id string) bool { return f.AnswerEvent(id, "result", []byte(`"allowed-once"`), "") }
	a, x := start("a")
	b, y := start("b")
	if a == b || !allow(a) || allow(a) || <-x != approval.OutcomeAllowedOnce || allow(a) {
		t.Fatal("duplicate or misrouted")
	}
	cancel()
	if <-y != approval.OutcomeCancelled || allow(b) || f.AskWaiterCount() != 0 {
		t.Fatal("late approval")
	}
}
