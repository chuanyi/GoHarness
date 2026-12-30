// Package commandfeedback ports @deepseek-ai/dsh-command-feedback: the
// log-only `feedback/record` event, the `/feedback` slash command, and the
// `sessionFeedback` Remote (record) a product surface records a
// Session-level remark through. Recording never starts model work and the
// event never enters model history.
package commandfeedback

import (
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	gateway "go-harness/host/typert/gateway"
	"go-harness/interaction/commands"
	messagefeedback "go-harness/interaction/message-feedback"
)

// PluginName is the cordis plugin name.
const PluginName = "command-feedback"

// ServiceName is the dsh service key (ctx.sessionFeedback).
const ServiceName = "sessionFeedback"

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"commands", "sessions", "typertGateway"},
		Apply:  apply,
	}
}

// Record appends one `feedback/record` event (dsh recordFeedback).
// Surrounding whitespace is discarded and blank text is recorded as absent;
// an entry with neither text nor category is still recorded.
func Record(sess *session.Session, text, category string) {
	data := map[string]any{}
	if t := strings.TrimSpace(text); t != "" {
		data["text"] = t
	}
	if category != "" {
		data["category"] = category
	}
	sess.Append("feedback/record", data)
}

type recordReq struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text"`
	Category  string `json:"category"`
}

func apply(ctx *cordis.Context, _ any) error {
	rt, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName)
	if !ok {
		return fmt.Errorf("%s: commands service missing", PluginName)
	}
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return fmt.Errorf("%s: sessions service missing", PluginName)
	}
	g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
	if !ok {
		return fmt.Errorf("%s: typertGateway service missing", PluginName)
	}
	// sessionFeedback.record addresses a live Session only (dsh
	// SessionFeedbackService.record).
	gateway.RegisterTyped[recordReq](g, "sessionFeedback/record", func(_ *cordis.Context, r recordReq) (any, *gateway.RpcError) {
		if r.SessionID == "" {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, "sessionId is required", nil)
		}
		if r.Category != "" && !messagefeedback.IsCategory(r.Category) {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, fmt.Sprintf("invalid category %q", r.Category), nil)
		}
		sess, ok := store.Get(r.SessionID)
		if !ok {
			return map[string]any{"ok": false, "error": map[string]any{"code": "session-not-found", "sessionId": r.SessionID}}, nil
		}
		Record(sess, r.Text, r.Category)
		return map[string]any{"ok": true, "value": map[string]any{"recorded": true}}, nil
	})
	if _, err := ctx.Provide(ServiceName, struct{}{}, nil); err != nil {
		return fmt.Errorf("%s: provide %s: %w", PluginName, ServiceName, err)
	}
	_, err := rt.Register(commands.CommandDefinition{
		Name:        "feedback",
		Description: "Record feedback about this session",
		Input: &commands.CommandInputDescriptor{
			Hint: "<text>",
		},
		// recordInput=false: the handler owns its own `feedback/record`
		// event so the log does not duplicate the payload under command/run.
		RecordInput: ptrBool(false),
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			if strings.TrimSpace(inv.RawInput) == "" {
				return commands.CommandResult{
					Kind: commands.ResultError,
					Text: "Feedback text is required. Usage: /feedback <text>",
				}, nil
			}
			if inv.Session != nil {
				Record(inv.Session, inv.RawInput, "")
			}
			return commands.CommandResult{
				Kind: commands.ResultSuccess,
				Text: fmt.Sprintf("Feedback recorded for session %s.", inv.SessionID),
			}, nil
		},
	})
	if err != nil {
		return fmt.Errorf("%s: register /feedback: %w", PluginName, err)
	}
	return nil
}

func init() { loader.Register(PluginName, Plugin()) }

func ptrBool(b bool) *bool { return &b }
