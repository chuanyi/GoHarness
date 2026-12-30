package sessioncontroller

// Web approval decider: bridges the approval service to the browser's
// approval answerer.

import (
	"bytes"
	"context"
	"encoding/json"

	"gocordis/cordis"

	gateway "go-harness/host/typert/gateway"
	"go-harness/interaction/user-approval"
)

// installWebApprovalDecider hooks the approval service's SetDecider so each
// ask becomes the dsh `approval/request` remote waterfall (a forwarded
// Host event, API_REMOTE_FORWARDED_EVENTS): the request is
// {toolName, callId?, reason?, displayReason?} routed to the agent's
// client scope by the frame's agentId, and the answer is the bare
// ApprovalOutcome the dsh ui-approval panel returns. No-op when the
// approval service is missing.
//
// Earlier revisions published `approval/asked` with the session id as the
// request and the frame as agentId: the 0.1.7 panel listens only to
// `approval/request`, so every ask timed out and approval-gated tools
// never ran from the browser.
func (sc *Controller) installWebApprovalDecider() {
	app, ok := cordis.GetAs[*approval.Service](sc.ctx, "approval")
	if !ok {
		return
	}
	app.SetDecider(webApprovalDecider(gateway.GlobalEventForwarder().PublishAsk))
}

// askFunc is the forwarder's waterfall ask (injectable for tests).
type askFunc func(ctx context.Context, event string, args []any) (json.RawMessage, error)

func webApprovalDecider(ask askFunc) approval.Decider {
	return func(req approval.Request) approval.Outcome {
		request := map[string]any{"toolName": req.ToolName}
		if req.CallID != "" {
			request["callId"] = req.CallID
		}
		if req.Reason != "" {
			request["reason"] = req.Reason
		}
		if len(req.DisplayReason) > 0 {
			request["displayReason"] = req.DisplayReason
		}
		if req.Arguments != nil {
			if args, err := json.Marshal(req.Arguments); err == nil && len(args) <= 32<<10 {
				request["arguments"] = json.RawMessage(args)
			}
		}
		ctx := req.Signal
		if ctx == nil {
			ctx = context.Background()
		}
		raw, err := ask(ctx, "approval/request", []any{request, req.AgentID})
		if err != nil {
			if ctx.Err() != nil {
				return approval.OutcomeCancelled
			}
			return approval.OutcomeUnavailable
		}
		// Presets accept only the exact outcome or single-field legacy shape.
		if req.ToolName == "permission_preset" {
			return decodePresetAnswer(raw)
		}
		return decodeApprovalAnswer(raw)
	}
}

// decodeApprovalAnswer reads the answerer's outcome: the bare string dsh
// returns, or a legacy {outcome} object.
func decodeApprovalAnswer(raw json.RawMessage) approval.Outcome {
	var outcome string
	if json.Unmarshal(raw, &outcome) == nil {
		return approval.NormalizeOutcome(outcome)
	}
	var legacy struct {
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal(raw, &legacy) == nil {
		return approval.NormalizeOutcome(legacy.Outcome)
	}
	return approval.OutcomeUnavailable
}

func decodePresetAnswer(raw json.RawMessage) approval.Outcome {
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		return approval.OutcomeUnavailable
	}
	if raw[0] == '{' {
		d := json.NewDecoder(bytes.NewReader(raw))
		_, _ = d.Token()
		key, err := d.Token()
		if err != nil || key != "outcome" || d.Decode(&raw) != nil || d.More() {
			return approval.OutcomeUnavailable
		}
	}
	var outcome string
	if json.Unmarshal(raw, &outcome) != nil {
		return approval.OutcomeUnavailable
	}
	return approval.NormalizeOutcome(outcome)
}
