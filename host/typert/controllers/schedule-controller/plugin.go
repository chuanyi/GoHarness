// Package schedulecontroller serves the dsh 0.1.7 `schedule` Remote
// namespace over the Host schedule service (core/schedule):
//
//   - schedule/catalog — every retained task with its Session binding.
//   - schedule/list    — one Session's active records.
//   - schedule/create  — bind a new reminder to an existing Session.
//   - schedule/delete  — delete one task of a Session.
//   - schedule/update  — compare-and-update name / instruction / timing.
//   - schedule/history — one newest-first page of saved deliveries.
//
// It also bridges the Go-internal `schedule/changed` event onto the wire
// (the browser refetches its catalogs on it). None of these activate a
// Session.
package schedulecontroller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/schedule"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	gateway "go-harness/host/typert/gateway"
)

func init() { loader.Register("schedule-controller", Plugin()) }

type catalogReq struct{}

type listReq struct {
	SessionID string `json:"sessionId"`
}

type createReq struct {
	SessionID    string          `json:"sessionId"`
	Prompt       string          `json:"prompt"`
	Title        string          `json:"title"`
	AfterSeconds json.RawMessage `json:"after_seconds"`
	At           json.RawMessage `json:"at"`
	EverySeconds json.RawMessage `json:"every_seconds"`
	Daily        json.RawMessage `json:"daily"`
	Weekly       json.RawMessage `json:"weekly"`
	Cron         json.RawMessage `json:"cron"`
}

type deleteReq struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
}

type updateReq struct {
	SessionID string          `json:"sessionId"`
	ID        string          `json:"id"`
	Expected  json.RawMessage `json:"expected"`
	Change    json.RawMessage `json:"change"`
	Title     *string         `json:"title"`
	Prompt    *string         `json:"prompt"`
}

type historyReq struct {
	SessionID string  `json:"sessionId"`
	ID        string  `json:"id"`
	Limit     float64 `json:"limit"`
	Before    string  `json:"before"`
}

// Plugin registers the Remote methods and the change bridge.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "schedule-controller",
		Inject: []string{"typertGateway", schedule.ServiceName},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("schedule-controller: typertGateway service not available")
			}
			svc, ok := cordis.GetAs[*schedule.Service](ctx, schedule.ServiceName)
			if !ok {
				return fmt.Errorf("schedule-controller: schedule service not available")
			}
			register(g, svc)
			dispose, err := cordis.On(ctx, schedule.ChangedEvent, func(struct{}) {
				gateway.GlobalEventForwarder().PublishEmit("schedule/changed", []any{})
			})
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error { dispose(); return nil }, nil
			})
		},
	}
}

func decodeAny(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}

func internalErr(err error) *gateway.RpcError {
	var ie *schedule.InputError
	if errors.As(err, &ie) {
		return gateway.RpcErr(ie.Code, ie.Message, map[string]any{})
	}
	return gateway.RpcErr("gateway/internal", err.Error(), map[string]any{})
}

func register(g *gateway.Gateway, svc *schedule.Service) {
	gateway.RegisterTyped[catalogReq](g, "schedule/catalog", func(_ *cordis.Context, _ catalogReq) (any, *gateway.RpcError) {
		return svc.Catalog(), nil
	})
	gateway.RegisterTyped[listReq](g, "schedule/list", func(_ *cordis.Context, req listReq) (any, *gateway.RpcError) {
		if req.SessionID == "" {
			return nil, gateway.NewRpcError(gateway.CodeBadRequest, "schedule/list: sessionId is required")
		}
		return svc.List(req.SessionID), nil
	})
	gateway.RegisterTyped[createReq](g, "schedule/create", func(ctx *cordis.Context, req createReq) (any, *gateway.RpcError) {
		id := req.SessionID
		if !filepath.IsLocal(id) || id == "." || strings.ContainsAny(id, "/\\:") {
			return nil, gateway.NewRpcError(gateway.CodeBadRequest, "schedule/create: a valid sessionId is required")
		}
		if workspaces, ok := cordis.GetAs[gateway.WorkspaceBackend](ctx, gateway.ServiceNameWorkspaceBackend); ok && workspaces.IsArchived(id) {
			return nil, gateway.RpcErr("session/archived", "restore the session before scheduling work", nil)
		}
		var header *session.Header
		if sessions, ok := cordis.GetAs[*session.Store](ctx, "sessions"); ok {
			if sess, ok := sessions.Get(id); ok {
				h := sess.Header()
				header = &h
			}
		}
		if header == nil {
			if store, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence"); ok {
				var err error
				header, err = store.Stat(id)
				if err != nil {
					return nil, internalErr(err)
				}
			}
		}
		if header == nil || header.ID != id || header.Origin == "subagent" {
			return nil, gateway.RpcErr("session/not-found", "a main session is required", nil)
		}
		record, err := svc.Create(id, schedule.CreateRequest{
			Prompt: req.Prompt, Title: req.Title, AfterSeconds: decodeAny(req.AfterSeconds),
			At: decodeAny(req.At), EverySeconds: decodeAny(req.EverySeconds),
			Daily: decodeAny(req.Daily), Weekly: decodeAny(req.Weekly), Cron: decodeAny(req.Cron),
		})
		if err != nil {
			return nil, internalErr(err)
		}
		return record, nil
	})
	gateway.RegisterTyped[deleteReq](g, "schedule/delete", func(_ *cordis.Context, req deleteReq) (any, *gateway.RpcError) {
		if req.SessionID == "" || req.ID == "" {
			return nil, gateway.NewRpcError(gateway.CodeBadRequest, "schedule/delete: sessionId and id are required")
		}
		res, err := svc.Delete(req.SessionID, schedule.ScheduleID(req.ID))
		if err != nil {
			return nil, internalErr(err)
		}
		return res, nil
	})
	gateway.RegisterTyped[updateReq](g, "schedule/update", func(_ *cordis.Context, req updateReq) (any, *gateway.RpcError) {
		if req.SessionID == "" || req.ID == "" {
			return nil, gateway.NewRpcError(gateway.CodeBadRequest, "schedule/update: sessionId and id are required")
		}
		r := schedule.UpdateRequest{
			SessionID: req.SessionID, ID: schedule.ScheduleID(req.ID),
			Expected: decodeAny(req.Expected), Title: req.Title, Prompt: req.Prompt,
		}
		if change := decodeAny(req.Change); change != nil {
			tc, err := schedule.DecodeTimingChange(change)
			if err != nil {
				var ie *schedule.InputError
				errors.As(err, &ie)
				return schedule.UpdateResult{Err: &schedule.ToolError{Code: ie.Code, Message: ie.Message}}, nil
			}
			r.Change = tc
		}
		res, err := svc.Update(r)
		if err != nil {
			return nil, internalErr(err)
		}
		return res, nil
	})
	gateway.RegisterTyped[historyReq](g, "schedule/history", func(_ *cordis.Context, req historyReq) (any, *gateway.RpcError) {
		limit := int(req.Limit)
		if float64(limit) != req.Limit {
			limit = 0
		}
		res, err := svc.History(schedule.HistoryRequest{SessionID: req.SessionID, ID: schedule.ScheduleID(req.ID), Limit: limit, Before: req.Before})
		if err != nil {
			return nil, internalErr(err)
		}
		return res, nil
	})
}
