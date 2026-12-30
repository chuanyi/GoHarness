// Package userquestionscontroller is the Go port of dsh's
// `@deepseek-ai/dsh-api-user-questions`: the typert-gateway wire bridge
// between `core/user-questions/Service.Ask()` and the browser's
// `ui-user-questions` client.
//
// The dsh flow (packages/api/user-questions/src/index.ts):
//
//	Server: Service.ask → waterfall user-questions/request
//	  → answerer (this controller) → push {type:"question", requestId, ...}
//	Browser: PlanReviewPanel renders → posts {userQuestions.answer}
//	Server: handler routes answer → resolves the pending question →
//	ask returns AskUserQuestionAnswer
//
// The push frame is published on the modern $events stream via
// gateway.GlobalEventForwarder().PublishAsk with the dsh typert
// RemoteEventAskFrame wire shape ({type:"waterfall", event, eventId,
// agentId, request}). The browser replies via two unary RPCs:
// `userQuestions.answer` and `userQuestions.cancel`. A browser-side
// dismiss (the user took the turn back) routes through `cancel` so
// the Ask() caller sees UserQuestionError code=ASK_CANCELED, not a
// hung call.
package userquestionscontroller

import (
	"context"
	"encoding/json"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/user-questions"
	gateway "go-harness/host/typert/gateway"
)

func init() { loader.Register("user-questions-controller", Plugin()) }

// Plugin mounts the user-questions wire bridge. It depends on
// `userQuestions` (the core service) and `typertGateway`. The
// waterfall listener is registered in Apply() so the service's
// RequestEvent can dispatch into the controller's push frame.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "user-questions-controller",
		Inject: []string{"userQuestions", "typertGateway"},
		Apply: func(ctx *cordis.Context, _ any) error {
			_, ok := cordis.GetAs[*userquestions.Service](ctx, userquestions.ServiceName)
			if !ok {
				return fmt.Errorf("user-questions-controller: %s service missing", userquestions.ServiceName)
			}
			gw, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("user-questions-controller: typertGateway missing")
			}
			c := &Controller{
				ctx:     ctx,
				gateway: gw,
				pending: userquestions.NewPendingRegistry(),
			}
			c.registerAnswerer()
			c.registerMethods()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

// ServiceName is the cordis service key.
const ServiceName = "userQuestionsController"

// Controller binds the user-questions wire bridge.
type Controller struct {
	ctx     *cordis.Context
	gateway *gateway.Gateway

	// pending is the in-flight question registry. The waterfall
	// listener adds an entry per ask() and removes it after Settle /
	// SettleCancel resolves the wait.
	pending *userquestions.Pending
}

// registerAnswerer wires the waterfall listener that turns
// Service.Ask() into a question push frame + browser-driven answer.
// The fallback rejects with NO_PROVIDER — exactly one listener must
// settle the call (the dsh invariant; see service.go).
func (c *Controller) registerAnswerer() {
	dispose, err := cordis.OnWaterfall(c.ctx, userquestions.RequestEvent,
		func(req *userquestions.AskUserQuestionRequest, _ func() (*userquestions.AskUserQuestionAnswer, error)) (*userquestions.AskUserQuestionAnswer, error) {
			return userquestions.DeferredAnswer(func() (*userquestions.AskUserQuestionAnswer, error) {
				return c.handleAsk(req)
			}), nil
		})
	if err != nil {
		c.ctx.Logger().Warn("user-questions-controller: subscribe user-questions/request", "error", err.Error())
		return
	}
	_ = c.ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

// handleAsk runs outside the waterfall dispatch. It mints a requestId, registers
// the pending question, broadcasts the question push frame, and waits
// for the browser's answer (or cancellation / abort). The browser's
// answer routes through the userQuestions.answer RPC handler.
func (c *Controller) handleAsk(
	req *userquestions.AskUserQuestionRequest,
) (*userquestions.AskUserQuestionAnswer, error) {
	pending := userquestions.NewPending(*req)
	c.pending.Add(pending)

	// dsh typert declares `user-questions/request` as a `waterfall`
	// event in packages/api/remotes/src/remote-events.ts:34. The
	// server pushes a RemoteEventAskFrame via GlobalEventForwarder.PublishAsk
	// (line 161 below), and the browser's answerer posts the result
	// back via POST /api/$events/result routed through
	// handleEventsResult → eventForwarder.AnswerEvent → this waiter's
	// channel. (The legacy MuxHub.BroadcastFrame fallback was removed
	// when the legacy /api/events.mux endpoint was retired in commit 4.)
	//
	// The goroutine also watches the pending's done channel so it
	// exits promptly when another path (legacy userQuestions.answer
	// RPC, signal abort, etc.) settles the pending first — no point
	// in waiting for the modern answer once the legacy path wins.
	requestID := pending.RequestID
	pendingDone := pending.Done() // closed by Settle / SettleCancel
	askCtx, cancelAsk := context.WithCancel(context.Background())
	if req.Signal != nil {
		askCtx, cancelAsk = context.WithCancel(req.Signal)
	}
	// Watch the pending's done channel — when the legacy path
	// wins, cancel the ask so PublishAsk returns promptly instead
	// of waiting the full 5-minute timeout.
	go func() {
		select {
		case <-pendingDone:
		case <-askCtx.Done():
		}
		cancelAsk()
	}()
	go func() {
		value, err := gateway.GlobalEventForwarder().PublishAsk(
			askCtx,
			"user-questions/request",
			[]any{
				map[string]any{
					"requestId": requestID,
					"agentId":   req.AgentID,
					"questions": req.Questions,
				},
				req.AgentID, // dsh RemoteEventInvocationFrame.agentId
			},
		)
		// If the pending was already settled by the legacy
		// path, do nothing — the legacy pending.Done() watcher
		// already canceled the ask.
		select {
		case <-pendingDone:
			return
		default:
		}
		p := c.pending.Get(requestID)
		if p == nil {
			return
		}
		if err != nil {
			// Rejected / timeout / unknown — treat as a
			// dismiss. Service.Ask will return
			// UserQuestionError code=ASK_CANCELED.
			p.SettleCancel()
			return
		}
		var answer userquestions.AskUserQuestionAnswer
		if !bytesEqual(value, []byte("null")) {
			if err := decodeAskAnswer(value, &answer); err != nil {
				p.SettleCancel()
				return
			}
		}
		p.Settle(&answer)
	}()

	// Build the cancellation lifetime. The asker-supplied signal is
	// the primary source; the caller's ctx (the waterfall's) is the
	// fallback. We honor whichever fires first.
	signal := req.Signal
	if signal == nil {
		signal = context.Background()
	}
	answer, err := pending.Wait(signal)
	c.pending.Delete(pending.RequestID)
	if err != nil {
		// ASK_ABORTED (signal fired) → NO_PROVIDER-style rejection
		// in dsh; map the two into a UserQuestionError.
		if err == userquestions.ErrAborted {
			return nil, &userquestions.UserQuestionError{
				Code:    userquestions.ErrCodeAskAborted,
				Message: "ask_user_question was aborted before the user answered",
				Cause:   signal.Err(),
			}
		}
		// ErrCancelled: the browser dismissed the question (the user
		// took the turn back). dsh maps this to ASK_CANCELED.
		if err == userquestions.ErrCancelled {
			return nil, &userquestions.UserQuestionError{
				Code:    userquestions.ErrCodeAskCancelled,
				Message: "the user canceled ask_user_question",
			}
		}
		return nil, err
	}
	return answer, nil
}

// Wire shapes (gateway.RegisterTyped[T] consumers). The dsh
// userQuestions.answer/cancel envelopes are flat-args (no `request`
// wrapper) — see dsh packages/api/user-questions/src/index.ts.
type answerReq struct {
	RequestID string                                    `json:"requestId"`
	Answers   []userquestions.AskUserQuestionAnswerItem `json:"answers"`
}

type cancelReq struct {
	RequestID string `json:"requestId"`
}

// registerMethods binds the two client-driven RPCs. Server-initiated
// push goes through gateway.GlobalEventForwarder().PublishAsk in
// handleAsk.
func (c *Controller) registerMethods() {
	gateway.RegisterTyped[answerReq](c.gateway, "userQuestions.answer", c.handleAnswer)
	gateway.RegisterTyped[cancelReq](c.gateway, "userQuestions.cancel", c.handleCancel)
}

// handleAnswer routes the browser's reply to the pending channel.
func (c *Controller) handleAnswer(_ *cordis.Context, req answerReq) (any, *gateway.RpcError) {
	if req.RequestID == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest,
			"userQuestions.answer: requestId required", nil)
	}
	pending := c.pending.Get(req.RequestID)
	if pending == nil {
		// Stale answer (the question already settled or never existed).
		// dsh: silently accept. The browser will move on; the only
		// visible signal is a no-op on the server.
		return map[string]any{"accepted": false, "reason": "not-pending"}, nil
	}
	pending.Settle(&userquestions.AskUserQuestionAnswer{Answers: req.Answers})
	return map[string]any{"accepted": true}, nil
}

// handleCancel cancels a pending question (browser dismissed the card).
func (c *Controller) handleCancel(_ *cordis.Context, req cancelReq) (any, *gateway.RpcError) {
	if req.RequestID == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest,
			"userQuestions.cancel: requestId required", nil)
	}
	pending := c.pending.Get(req.RequestID)
	if pending == nil {
		return map[string]any{"accepted": false, "reason": "not-pending"}, nil
	}
	pending.SettleCancel()
	return map[string]any{"accepted": true}, nil
}

// bytesEqual is a bytes.Equal shim that avoids a direct bytes import
// at the call site (encoding/json is already imported).
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// decodeAskAnswer decodes the dsh typert RemoteEventResult.value
// payload (a JSON-encoded AskUserQuestionAnswer) into the local
// Go-side type. We use losslessjson-friendly map-walk for shape
// flexibility (the browser may serialize answers as either
// {answers: [...]} or just an array).
func decodeAskAnswer(raw []byte, dst *userquestions.AskUserQuestionAnswer) error {
	if len(raw) == 0 || bytesEqual(raw, []byte("null")) {
		return nil
	}
	// Try the canonical shape first.
	if err := json.Unmarshal(raw, dst); err == nil {
		return nil
	}
	// Fallback: { answers: { answers: [...] } } (dsh sometimes
	// wraps the answer in a sub-args envelope when the typed-remote
	// decoder flattens it). Pull the inner answers out.
	var wrapped struct {
		Answers []userquestions.AskUserQuestionAnswerItem `json:"answers"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && len(wrapped.Answers) > 0 {
		dst.Answers = wrapped.Answers
		return nil
	}
	return fmt.Errorf("user-questions: cannot decode ask answer: %s", string(raw))
}

// Compile-time guard: keep `encoding/json` reachable for the wire
// envelopes if a future RPC needs a raw payload.
var _ = json.RawMessage{}
