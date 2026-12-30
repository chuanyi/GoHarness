package userquestionscontroller_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/user-questions"
	uqcontroller "go-harness/host/typert/controllers/user-questions-controller"
	gateway "go-harness/host/typert/gateway"
)

// defaultJSONUnmarshal is the shim used by the jsonUnmarshal helper.
var defaultJSONUnmarshal = json.Unmarshal

// capturedFrame is one broadcast frame observed by the test recorder.
type capturedFrame struct {
	payload map[string]any
	ts      time.Time
}

// recorder is the test-side counterpart of gateway.Hub.SetTestRecorder.
type recorder struct {
	mu        sync.Mutex
	frames    []capturedFrame
	lastFrame *capturedFrame
}

// Record is the testRecorder interface contract.
func (r *recorder) Record(payload map[string]any) {
	frame := capturedFrame{payload: payload, ts: time.Now()}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, frame)
	r.lastFrame = &frame
}

func (r *recorder) last() (capturedFrame, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.frames) == 0 {
		return capturedFrame{}, false
	}
	return r.frames[len(r.frames)-1], true
}

// mountAll wires core/user-questions + the controller into a fresh
// cordis context with a gateway. Tests observe question frames via
// gateway.GlobalEventForwarder().Subscribe() — the dsh-aligned
// RemoteEventAskFrame path on the modern $events stream.
func mountAll(t *testing.T) (*cordis.Context, *gateway.Gateway, *userquestions.Service) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(userquestions.Plugin(), nil); err != nil {
		t.Fatalf("mount user-questions: %v", err)
	}

	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "typert-gateway",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("typertGateway", gw, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount typert-gateway: %v", err)
	}
	if _, err := ctx.Plugin(uqcontroller.Plugin(), nil); err != nil {
		t.Fatalf("mount user-questions-controller: %v", err)
	}
	svc, _ := cordis.GetAs[*userquestions.Service](ctx, userquestions.ServiceName)
	return ctx, gw, svc
}

// waitForAskFrame subscribes to the modern $events bus and waits for
// the user-questions/request RemoteEventAskFrame containing the
// controller's requestId. dsh wire shape (forwarder.go:209-210):
//
//	{type:"waterfall", event:"user-questions/request", eventId,
//	 agentId, request: {requestId, agentId, questions:[…]}}
func waitForAskFrame(t *testing.T, timeout time.Duration) string {
	t.Helper()
	modernCh, modernUnsub := gateway.TapSubscribeForTest(gateway.GlobalEventForwarder(), 32)
	defer modernUnsub()
	deadline := time.After(timeout)
	for {
		select {
		case raw := <-modernCh:
			var f map[string]any
			if err := jsonUnmarshal(raw, &f); err != nil {
				continue
			}
			evt, _ := f["event"].(string)
			if evt != "user-questions/request" {
				continue
			}
			// dsh typert RemoteEventAskFrame carries the question in
			// `request` (positional arg[0] forwarded via PublishAsk).
			if reqAny, ok := f["request"].(map[string]any); ok {
				if id, _ := reqAny["requestId"].(string); id != "" {
					return id
				}
			}
		case <-deadline:
			t.Fatalf("no user-questions/request frame on $events within %s", timeout)
			return ""
		}
	}
}

// TestFullAskAnswerFlow: ask() → push frame on $events →
// userQuestions.answer resolves the wait → ask() returns the answer.
func TestFullAskAnswerFlow(t *testing.T) {
	ctx, gw, svc := mountAll(t)
	_ = ctx

	// Spawn a goroutine that drives the question push + answer.
	type result struct {
		answer *userquestions.AskUserQuestionAnswer
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		got, err := svc.Ask(userquestions.AskUserQuestionRequest{
			Questions: []userquestions.AskUserQuestionItem{
				{
					ID:       "plan-review",
					Question: "Approve this plan?",
					Detail:   "# My plan\nbody",
					Options: []userquestions.AskUserQuestionOption{
						{Label: "Approve"},
						{Label: "Keep planning"},
					},
					Intent: &userquestions.AskUserQuestionIntent{
						Kind: "plan-review", Approve: "Approve",
					},
				},
			},
		})
		resultCh <- result{got, err}
	}()

	requestID := waitForAskFrame(t, 2*time.Second)
	if requestID == "" {
		t.Fatal("requestId missing from push frame")
	}

	// Drive the answer RPC: simulate the browser posting back.
	gw.SimulateClientRequest("userQuestions.answer", map[string]any{
		"requestId": requestID,
		"answers": []map[string]any{
			{"id": "plan-review", "selected": []string{"Approve"}},
		},
	})

	// ask() should return now.
	select {
	case r := <-resultCh:
		if r.err != nil {
			t.Fatalf("ask: %v", r.err)
		}
		if r.answer == nil || len(r.answer.Answers) != 1 {
			t.Fatalf("unexpected answer: %+v", r.answer)
		}
		if r.answer.Answers[0].Selected[0] != "Approve" {
			t.Fatalf("want Approve, got %v", r.answer.Answers[0].Selected)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask() did not return within 2s")
	}
}

// TestAskCancelReturnsAskCancelled: ask() → push frame → userQuestions.cancel
// → ask() returns UserQuestionError code ErrCodeAskCancelled.
func TestAskCancelReturnsAskCancelled(t *testing.T) {
	ctx, gw, svc := mountAll(t)
	_ = ctx

	type result struct {
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		_, err := svc.Ask(userquestions.AskUserQuestionRequest{
			Questions: []userquestions.AskUserQuestionItem{
				{ID: "review", Question: "Approve?"},
			},
		})
		resultCh <- result{err}
	}()

	requestID := waitForAskFrame(t, 2*time.Second)
	gw.SimulateClientRequest("userQuestions.cancel", map[string]any{
		"requestId": requestID,
	})

	select {
	case r := <-resultCh:
		if r.err == nil {
			t.Fatal("want cancel error, got nil")
		}
		var uqe *userquestions.UserQuestionError
		if !asUQE(r.err, &uqe) || uqe.Code != userquestions.ErrCodeAskCancelled {
			t.Fatalf("want ASK_CANCELLED, got %v", r.err) //nolint:misspell
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask() did not return after cancel")
	}
}

// TestAskAbortedSignalSurfaces: ask() with an already-canceled signal
// → ask() returns UserQuestionError code=ASK_ABORTED.
func TestAskAbortedSignalSurfaces(t *testing.T) {
	_, _, svc := mountAll(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{{ID: "q", Question: "Proceed?"}},
		Signal:    ctx,
	})
	var uqe *userquestions.UserQuestionError
	if !asUQE(err, &uqe) || uqe.Code != userquestions.ErrCodeAskAborted {
		t.Fatalf("want ASK_ABORTED, got %v", err)
	}
}

// TestStaleAnswerIsAccepted: a userQuestions.answer RPC for an
// unknown requestId is silently accepted (dsh: stale answer → no-op).
func TestStaleAnswerIsAccepted(t *testing.T) {
	_, gw, _ := mountAll(t)
	// Drive a non-existent requestId.
	gw.SimulateClientRequest("userQuestions.answer", map[string]any{
		"requestId": "uq-stale",
		"answers":   []map[string]any{{"id": "q", "selected": []string{"x"}}},
	})
	// No assertion on response shape — we only assert no panic.
}

// TestQuestionFrameShape: the pushed frame carries the dsh typert
// RemoteEventAskFrame payload (request: {requestId, agentId,
// questions:[…]}) on the modern $events stream.
func TestQuestionFrameShape(t *testing.T) {
	_, gw, svc := mountAll(t)
	type result struct{}
	resultCh := make(chan result, 1)
	go func() {
		_, _ = svc.Ask(userquestions.AskUserQuestionRequest{
			AgentID: "agent-1",
			Questions: []userquestions.AskUserQuestionItem{
				{ID: "q1", Question: "Proceed?"},
			},
		})
		resultCh <- result{}
	}()

	// Wait for the modern emit frame on $events and capture it for
	// shape assertions (requestId + agentId + questions).
	modernCh, modernUnsub := gateway.TapSubscribeForTest(gateway.GlobalEventForwarder(), 32)
	defer modernUnsub()
	var askFrame map[string]any
	deadline := time.After(2 * time.Second)
	for askFrame == nil {
		select {
		case raw := <-modernCh:
			var f map[string]any
			if err := jsonUnmarshal(raw, &f); err != nil {
				continue
			}
			if evt, _ := f["event"].(string); evt == "user-questions/request" {
				askFrame = f
			}
		case <-deadline:
			t.Fatal("no user-questions/request frame on $events within 2s")
		}
	}

	if askFrame["type"] != "waterfall" {
		t.Errorf("type = %v, want waterfall", askFrame["type"])
	}
	if askFrame["agentId"] != "agent-1" {
		t.Errorf("agentId = %v, want agent-1", askFrame["agentId"])
	}
	reqAny, ok := askFrame["request"].(map[string]any)
	if !ok {
		t.Fatalf("askFrame.request missing or not map: %+v", askFrame)
	}
	if reqAny["agentId"] != "agent-1" {
		t.Errorf("request.agentId = %v, want agent-1", reqAny["agentId"])
	}
	// Settle the pending question so the goroutine returns and
	// doesn't leak.
	if id, _ := reqAny["requestId"].(string); id != "" {
		gw.SimulateClientRequest("userQuestions.cancel", map[string]any{
			"requestId": id,
		})
	}
	<-resultCh
}

// TestModernBroadcastEmitsUserQuestionsRequest verifies the question
// push frame goes through the dsh typert RemoteEventAskFrame on the
// modern $events stream (the only path the new dsh web-frontend
// listens on via ctx.remote.$on('user-questions/request', ...)).
// The legacy MuxHub fallback was removed when the legacy
// /api/events.mux endpoint was retired in commit 4.
func TestModernBroadcastEmitsUserQuestionsRequest(t *testing.T) {
	_, gw, svc := mountAll(t)

	// Subscribe to the modern $events bus so we can inspect the
	// question frame the new browser would see.
	modernCh, modernUnsub := gateway.TapSubscribeForTest(gateway.GlobalEventForwarder(), 32)
	defer modernUnsub()

	type result struct {
		answer *userquestions.AskUserQuestionAnswer
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		got, err := svc.Ask(userquestions.AskUserQuestionRequest{
			Questions: []userquestions.AskUserQuestionItem{
				{
					ID:       "plan-review",
					Question: "Approve?",
					Detail:   "# Plan",
					Options:  []userquestions.AskUserQuestionOption{{Label: "Approve"}, {Label: "Keep planning"}},
					Intent:   &userquestions.AskUserQuestionIntent{Kind: "plan-review", Approve: "Approve"},
				},
			},
		})
		resultCh <- result{got, err}
	}()

	// Wait for the modern emit frame to land in $events.
	var modernFrame map[string]any
	deadline := time.After(2 * time.Second)
	for modernFrame == nil {
		select {
		case raw := <-modernCh:
			var f map[string]any
			if err := jsonUnmarshal(raw, &f); err == nil {
				if evt, _ := f["event"].(string); evt == "user-questions/request" {
					modernFrame = f
				}
			}
		case <-deadline:
			t.Fatal("no user-questions/request frame on $events within 2s")
		}
	}
	// Settle the pending so the goroutine returns (don't leak).
	if modernFrame != nil {
		if reqAny, ok := modernFrame["request"].(map[string]any); ok {
			if id, _ := reqAny["requestId"].(string); id != "" {
				gw.SimulateClientRequest("userQuestions.cancel", map[string]any{"requestId": id})
			}
		}
	}
	<-resultCh
}

// jsonUnmarshal is a tiny shim to keep the test file free of a
// direct encoding/json import in the helpers section.
var jsonUnmarshal = func(data []byte, v any) error {
	return defaultJSONUnmarshal(data, v)
}

// asUQE is a tiny shim around errors.As to keep imports minimal.
func asUQE(err error, target any) bool {
	if err == nil {
		return false
	}
	if uqe, ok := err.(*userquestions.UserQuestionError); ok {
		if p, ok := target.(**userquestions.UserQuestionError); ok {
			*p = uqe
			return true
		}
	}
	return false
}
