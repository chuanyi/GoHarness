package goalcontroller

import (
	"errors"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	gateway "go-harness/host/typert/gateway"
)

func init() { loader.Register("goal-controller", Plugin()) }

// Controller binds the goals/* RPC namespace onto the typert gateway.
type Controller struct {
	ctx         *cordis.Context
	gateway     *gateway.Gateway
	sessions    *session.Store
	projections *sessionproj.SessionProjectionRegistry
	runtime     *goal.Runtime
	service     *Service
}

// Plugin builds the goal-controller. It also instantiates and provides
// the process-local goal.Runtime (the per-session activation cache) so
// the driver + tool-goal + command-goal can share one runtime. We
// removed `goalRuntime` from Inject because the controller is the
// canonical source — cordis would otherwise demand it as a dependency
// before this Apply can run.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "goal-controller",
		Inject: []string{"typertGateway", "sessions", "sessionProjections"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return missingErr("typertGateway")
			}
			c := &Controller{
				ctx:      ctx,
				gateway:  g,
				sessions: getSessions(ctx),
			}
			if p, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, "sessionProjections"); ok {
				c.projections = p
			}
			// Provide (or reuse) the per-process goal.Runtime. The
			// driver, tools, and /goal command all consume the same
			// instance so activation updates propagate across the seam.
			rt, _ := cordis.GetAs[*goal.Runtime](ctx, "goalRuntime")
			if rt == nil {
				rt = goal.NewRuntime()
				if _, err := ctx.Provide("goalRuntime", rt, nil); err != nil {
					return fmt.Errorf("goal-controller: provide goalRuntime: %w", err)
				}
			}
			c.runtime = rt
			c.service = NewService(ctx, c.sessions, c.projections, c.runtime)
			c.registerMethods()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

func getSessions(ctx *cordis.Context) *session.Store {
	s, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	return s
}

// Wire request shapes (gateway.RegisterTyped[T] consumers).
// DecodeEnvelope tries {args:{request:{...}}} first, then top-level —
// both shapes must satisfy the same struct, so json tags stay aligned
// with the dsh zod schema (control.ts CONTROL_ID_SCHEMAS).
// goalScope is the agent scope every goals/* method carries. dsh 0.1.7
// Typert scopes them to the agent (`scope: {context: "agent", wire:
// "agentId"}`), so the browser posts `agentId` (a SessionId value);
// `sessionId` is still accepted for older callers.
type goalScope struct {
	AgentID   string `json:"agentId"`
	SessionID string `json:"sessionId"`
}

func (s goalScope) sessionID() string {
	if s.AgentID != "" {
		return s.AgentID
	}
	return s.SessionID
}

// create/edit fields arrive inside the `request` envelope; DecodeEnvelope
// decodes the sibling args (agentId, ref) first and the request on top.
type goalCreateReq struct {
	goalScope
	Objective     string `json:"objective"`
	MaxGoalRounds int    `json:"maxGoalRounds,omitempty"`
}

type goalEditReq struct {
	goalScope
	Ref       goalRefWire `json:"ref"`
	Objective *string     `json:"objective,omitempty"`
	MaxRounds *int        `json:"maxGoalRounds,omitempty"`
}

type goalRefReq struct {
	goalScope
	Ref goalRefWire `json:"ref"`
}

type goalClearReq struct {
	goalScope
	Ref goalRefWire `json:"ref"`
}

type goalGetReq struct {
	goalScope
}

// goalRefWire is the wire-shape GoalRef — flat id + revision fields
// the browser posts (mirrors dsh SessionRef / GoalRef zod schemas).
type goalRefWire struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
}

func (w goalRefWire) toGoalRef() goal.GoalRef {
	return goal.GoalRef{ID: goal.GoalId(w.ID), Revision: w.Revision}
}

// registerMethods binds the six goals/* RPC handlers. Wire names use
// the dsh Typert `<namespace>/<method>` convention; gateway.Register
// also accepts the dot form (legacy alias), so the typed dsh frontend
// and any dot-form callers both land on the same handler.
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[goalCreateReq](g, "goals/create", c.handleCreate)
	gateway.RegisterTyped[goalEditReq](g, "goals/edit", c.handleEdit)
	gateway.RegisterTyped[goalRefReq](g, "goals/pause", c.handlePause)
	gateway.RegisterTyped[goalRefReq](g, "goals/resume", c.handleResume)
	gateway.RegisterTyped[goalRefReq](g, "goals/complete", c.handleComplete)
	gateway.RegisterTyped[goalClearReq](g, "goals/clear", c.handleClear)
	gateway.RegisterTyped[goalGetReq](g, "goals/get", c.handleGet)
}

// handleGet: goals/get (dsh 0.1.7). Returns the current GoalView, or no
// value (dsh `undefined`) when the session has no current goal.
func (c *Controller) handleGet(_ *cordis.Context, req goalGetReq) (any, *gateway.RpcError) {
	a, rpcErr := c.resolveAgent(req.sessionID())
	if rpcErr != nil {
		return nil, rpcErr
	}
	view := c.service.Get(a)
	if view == nil {
		return gateway.OmitValue, nil
	}
	return view.WireView(), nil
}

// handleCreate: POST /api/goals/create. Returns the new ref.
func (c *Controller) handleCreate(_ *cordis.Context, req goalCreateReq) (any, *gateway.RpcError) {
	a, rpcErr := c.resolveAgent(req.sessionID())
	if rpcErr != nil {
		return nil, rpcErr
	}
	ref, err := c.service.Create(a, goal.CreateGoalRequest{
		Objective:     req.Objective,
		MaxGoalRounds: req.MaxGoalRounds,
	})
	if err != nil {
		return nil, toRpcErr(err, map[string]any{"sessionId": req.sessionID()})
	}
	return refResponse(ref), nil
}

// handleEdit: POST /api/goals/edit. Returns the new ref.
func (c *Controller) handleEdit(_ *cordis.Context, req goalEditReq) (any, *gateway.RpcError) {
	a, rpcErr := c.resolveAgent(req.sessionID())
	if rpcErr != nil {
		return nil, rpcErr
	}
	ref, err := c.service.Edit(a, req.Ref.toGoalRef(), goal.EditGoalRequest{
		Objective:     req.Objective,
		MaxGoalRounds: req.MaxRounds,
	})
	if err != nil {
		return nil, toRpcErr(err, map[string]any{"sessionId": req.sessionID(), "id": req.Ref.ID})
	}
	return refResponse(ref), nil
}

func (c *Controller) handlePause(_ *cordis.Context, req goalRefReq) (any, *gateway.RpcError) {
	return c.refMutation(req, "pause", c.service.Pause)
}

func (c *Controller) handleResume(_ *cordis.Context, req goalRefReq) (any, *gateway.RpcError) {
	return c.refMutation(req, "resume", c.service.Resume)
}

func (c *Controller) handleComplete(_ *cordis.Context, req goalRefReq) (any, *gateway.RpcError) {
	return c.refMutation(req, "complete", c.service.Complete)
}

// refMutation handles the three ops that take a session id + ref and
// return the new ref (pause/resume/complete).
func (c *Controller) refMutation(
	req goalRefReq,
	opLabel string,
	fn func(agent.Agent, goal.GoalRef) (goal.GoalRef, error),
) (any, *gateway.RpcError) {
	a, rpcErr := c.resolveAgent(req.sessionID())
	if rpcErr != nil {
		return nil, rpcErr
	}
	ref, err := fn(a, req.Ref.toGoalRef())
	if err != nil {
		return nil, toRpcErr(err, map[string]any{"sessionId": req.sessionID(), "id": req.Ref.ID, "operation": opLabel})
	}
	return refResponse(ref), nil
}

// handleClear: POST /api/goals/clear. Returns {cleared: true}.
func (c *Controller) handleClear(_ *cordis.Context, req goalClearReq) (any, *gateway.RpcError) {
	a, rpcErr := c.resolveAgent(req.sessionID())
	if rpcErr != nil {
		return nil, rpcErr
	}
	ref, err := c.service.Clear(a, req.Ref.toGoalRef())
	if err != nil {
		return nil, toRpcErr(err, map[string]any{"sessionId": req.sessionID(), "id": req.Ref.ID})
	}
	return map[string]any{"cleared": true, "ref": refValue(ref)}, nil
}

// resolveAgent looks up the live agent by session id; missing agents
// raise session-not-found on the wire (the dsh closed-union vocabulary).
func (c *Controller) resolveAgent(sessionID string) (agent.Agent, *gateway.RpcError) {
	registry, ok := cordis.GetAs[*agent.AgentRegistry](c.ctx, "agents")
	if !ok {
		return nil, absent()
	}
	a, ok := registry.Get(sessionID)
	if !ok {
		return nil, gateway.RpcErr("session/not-found",
			"session "+sessionID+" is not live",
			map[string]any{"sessionId": sessionID})
	}
	return a, nil
}

// refResponse shapes the wire reply as `{ref: {id, revision}}` — the
// dsh goal response shape (single-message enqueue at control.ts).
func refResponse(ref goal.GoalRef) map[string]any {
	return map[string]any{"ref": refValue(ref)}
}

func refValue(ref goal.GoalRef) map[string]any {
	return map[string]any{"id": string(ref.ID), "revision": ref.Revision}
}

// toRpcErr maps a typed goal error to the dsh wire shape; unknown
// errors fall through as goal/internal. The wire code is the stable
// closed-union vocabulary (memory: go-harness-subagents-wire-name — same
// shape as subagent.error codes).
func toRpcErr(err error, details map[string]any) *gateway.RpcError {
	var ge *goal.GoalError
	if errors.As(err, &ge) {
		return gateway.RpcErr(ge.Code, ge.Message, details)
	}
	return gateway.RpcErr(gateway.CodeInternal, err.Error(), details)
}

func absent() *gateway.RpcError {
	return gateway.NewRpcError(gateway.CodeInternal, "goal runtime is not mounted")
}

func missingErr(name string) error {
	return fmt.Errorf("goal-controller: required cordis service missing: %s", name)
}
