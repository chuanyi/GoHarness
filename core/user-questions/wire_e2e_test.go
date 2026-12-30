package userquestions_test

// Wire-level e2e test for user-questions waterfall. Mirrors the
// dsh web-frontend's answerer path:
//   1. mount the controller, hook Service.Ask to its waterfall
//   2. subscribe to the in-process GlobalEventForwarder (the
//      hub that gatewayServeWS relays to the browser via $events)
//   3. Service.Ask in a goroutine; the controller's listener
//      publishes a RemoteEventAskFrame on GlobalEventForwarder
//   4. simulate the dsh client-connection's answerer: POST the
//      matching RemoteEventResult to /api/$events/result
//   5. Service.Ask returns the answer (Settled on the pending)
//
// This is the in-process analog of gateway-stream.host.spec.ts
// sendEventResult() — same wire shape, same eventId routing,
// but the upstream is PublishAsk (the go-harness waterfall
// server) and the answerer is the new $events/result RPC.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/core/user-questions"
	uqcontroller "go-harness/host/typert/controllers/user-questions-controller"
	"go-harness/host/typert/gateway"
)

// mountRig stands up a cordis context with the gateway and the
// user-questions-controller, and an httptest server backed by the
// gateway.Handler. Returns the base URL, the Service, the
// GlobalEventForwarder's subscription, and a teardown.
func mountRig(t *testing.T) (string, *userquestions.Service, func()) {
	t.Helper()
	ctx := cordis.New()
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
	gw := typertgateway.NewForTest(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "typert-gateway",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("typertGateway", gw, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount typert-gateway: %v", err)
	}
	// Mount agents so the controller's Plugin() Apply (Inject:
	// [.., "agents", ...]) can find it.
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
	// Mount the core user-questions service first (provides
	// "userQuestions"). Without this, the controller's
	// user-questions/request waterfall listener will register
	// against a no-op Service.
	if _, err := ctx.Plugin(userquestions.Plugin(), nil); err != nil {
		t.Fatalf("mount user-questions: %v", err)
	}
	// Mount the user-questions-controller LAST so its Inject
	// ["userQuestions", "typertGateway", "agents"] is satisfied.
	if _, err := ctx.Plugin(uqcontroller.Plugin(), nil); err != nil {
		t.Fatalf("mount user-questions-controller: %v", err)
	}
	svc, _ := cordis.GetAs[*userquestions.Service](ctx, userquestions.ServiceName)
	if svc == nil {
		t.Fatal("userQuestions service missing")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gw.Handler(w, r)
	}))
	baseURL := srv.URL
	teardown := func() {
		srv.Close()
	}
	return baseURL, svc, teardown
}

func httpDo(t *testing.T, method, u string, body []byte) []byte {
	t.Helper()
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	out := make([]byte, 0, 512)
	buf := make([]byte, 512)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	return out
}

// TestWireRoundTrip_AskThenAnswerViaResultRPC is the smoke test
// for the modern dsh waterfall. It confirms the in-process
// GlobalEventForwarder carries the ask frame AND that the
// $events/result HTTP RPC routes the answer back to the
// PublishAsk waiter.
func TestWireRoundTrip_AskThenAnswerViaResultRPC(t *testing.T) {
	baseURL, svc, teardown := mountRig(t)
	defer teardown()

	// Subscribe to the modern $events stream (in-process). The
	// browser would consume this via the gatewayServeWS WS;
	// here we read it directly because GlobalEventForwarder is
	// what gatewayServeWS reads from.
	eventsCh, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	type result struct {
		answer *userquestions.AskUserQuestionAnswer
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ans, err := svc.Ask(userquestions.AskUserQuestionRequest{
			Questions: []userquestions.AskUserQuestionItem{
				{
					ID:       "plan-review",
					Question: "Approve?",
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
			Signal: ctx,
		})
		resultCh <- result{ans, err}
	}()

	// Read the ask frame from the modern $events stream. The
	// frame shape is what gatewayServeWS serializes to the WS:
	// {type:"item", streamId, value: <RemoteEventInvocationFrame>}
	// where value.type is "waterfall" (dsh wire) — the
	// RemoteEventEmitter dispatches waterfall frames to the
	// user-questions listener. We assert the wire shape here so
	// the test catches any future dsh protocol drift.
	var askEventID string
	deadline := time.After(5 * time.Second)
	for askEventID == "" {
		select {
		case <-deadline:
			t.Fatal("no ask frame on $events within 5s")
		case raw := <-eventsCh:
			var frame map[string]any
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			// dsh wire: RemoteEventInvocationFrame.type == "waterfall"
			if frame["type"] != "waterfall" {
				continue
			}
			eventName, _ := frame["event"].(string)
			if eventName != "user-questions/request" {
				continue
			}
			askEventID, _ = frame["eventId"].(string)
			t.Logf("WATERFALL frame: event=%s eventId=%s agentId=%v request=%v",
				eventName, askEventID, frame["agentId"], frame["request"])
		}
	}

	// Simulate the dsh web-frontend's answerer: POST the matching
	// RemoteEventResult to /api/$events/result. The shape is
	// exactly what packages/api/gateway/tests/gateway.host.spec.ts
	// sendEventResult() sends.
	ans := map[string]any{
		"answers": []map[string]any{
			{"id": "plan-review", "selected": []string{"Approve"}},
		},
	}
	ansJSON, _ := json.Marshal(ans)
	outcome := map[string]any{
		"kind":  "result",
		"value": json.RawMessage(ansJSON),
	}
	outcomeJSON, _ := json.Marshal(outcome)
	body := map[string]any{
		"type":   "client-request",
		"rpcId":  "test-rsp-1",
		"method": "$events/result",
		"payload": map[string]any{
			"args": map[string]any{
				"clientId": "test-client",
				"eventId":  askEventID,
				"outcome":  json.RawMessage(outcomeJSON),
			},
		},
	}
	bodyJSON, _ := json.Marshal(body)
	t.Logf("POST /api/$events/result body: %s", string(bodyJSON))
	respBody := httpDo(t, "POST", baseURL+"/api/$events/result", bodyJSON)
	t.Logf("POST /api/$events/result response: %s", string(respBody))

	// Service.Ask must return with the Approve answer.
	select {
	case r := <-resultCh:
		if r.err != nil {
			t.Fatalf("Service.Ask error: %v", r.err)
		}
		if r.answer == nil || len(r.answer.Answers) != 1 {
			t.Fatalf("unexpected answer: %+v", r.answer)
		}
		if r.answer.Answers[0].Selected[0] != "Approve" {
			t.Fatalf("expected Approve, got %v", r.answer.Answers[0].Selected)
		}
		t.Logf("answer received: %+v", r.answer.Answers[0])
	case <-time.After(5 * time.Second):
		t.Fatal("Service.Ask did not return within 5s after answer POST")
	}
}

// TestWireRoundTrip_CancelReturnsAskCancelled mirrors the same
// path with a cancel RPC instead of an answer. The browser's
// "dismiss" gesture routes through $events/result with
// outcome.kind="next" or a "rejected" — we use the legacy
// userQuestions.cancel RPC (which the controller still exposes for
// backward compat with the older dsh client-connection shape).
func TestWireRoundTrip_CancelReturnsAskCancelled(t *testing.T) {
	baseURL, svc, teardown := mountRig(t)
	defer teardown()
	eventsCh, unsub := typertgateway.TapSubscribeForTest(typertgateway.GlobalEventForwarder(), 32)
	defer unsub()

	type result struct{ err error }
	resultCh := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := svc.Ask(userquestions.AskUserQuestionRequest{
			Questions: []userquestions.AskUserQuestionItem{
				{ID: "plan-review", Question: "Approve?"},
			},
			Signal: ctx,
		})
		resultCh <- result{err}
	}()

	var askEventID string
	deadline := time.After(3 * time.Second)
	for askEventID == "" {
		select {
		case <-deadline:
			t.Fatal("no ask frame on $events within 3s")
		case raw := <-eventsCh:
			var frame map[string]any
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			// dsh wire: RemoteEventInvocationFrame.type == "waterfall"
			if frame["type"] != "waterfall" {
				continue
			}
			askEventID, _ = frame["eventId"].(string)
		}
	}

	// Use the modern $events/result with a dsh-native "rejected"
	// outcome (see packages/client/connection/tests/
	// fixture.client.spec.ts:1565-1580 — the canonical "user
	// dismissed" wire shape).
	outcome := map[string]any{
		"kind": "rejected",
		"error": map[string]any{
			"name":    "CancelError",
			"message": "The user canceled the dialog",
		},
	}
	outcomeJSON, _ := json.Marshal(outcome)
	body := map[string]any{
		"type":   "client-request",
		"rpcId":  "test-cxl-1",
		"method": "$events/result",
		"payload": map[string]any{
			"args": map[string]any{
				"clientId": "test-client",
				"eventId":  askEventID,
				"outcome":  json.RawMessage(outcomeJSON),
			},
		},
	}
	bodyJSON, _ := json.Marshal(body)
	respBody := httpDo(t, "POST", baseURL+"/api/$events/result", bodyJSON)
	t.Logf("$events/result cancel response: %s", string(respBody))

	select {
	case r := <-resultCh:
		if r.err == nil {
			t.Fatalf("expected %s, got nil", userquestions.ErrCodeAskCancelled)
		}
		if !strings.Contains(r.err.Error(), userquestions.ErrCodeAskCancelled) {
			t.Fatalf("expected %s, got %v", userquestions.ErrCodeAskCancelled, r.err)
		}
		t.Logf("cancel error: %v", r.err)
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not return within 3s")
	}
}
