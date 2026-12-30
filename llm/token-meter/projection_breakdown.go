package tokenmeter

// contextBreakdown projection unit (dsh @deepseek-ai/dsh-token-meter
// breakdown-projection.ts): heuristic composition of the next
// request's context. systemTokens + toolsTokens come from the newest
// `request/header`; messageTokens is the running fold of surface-
// eligible events (user/message, assistant/message, tool/result).
//
// Design notes (vs dsh):
//   - dsh folds messageTokens via the O(1) shadow-price protocol:
//     each surface append logs the price; each replace logs the
//     claim; the projection consumes the claim to shrink the total.
//     go-harness does not yet log shadow prices on compaction, so
//     this naive fold is correct under one rule: a `surfaceOp:
//     replace` PRESERVES the previous messageTokens (matches dsh
//     "replacement without a claim preserves the previous total").
//     Future work: implement the shadow-price claim protocol in
//     core/compaction-basic's surface replace events.
//
// Events consumed:
//   - `request/header`: updates systemTokens + toolsTokens from the
//     new envelope
//   - surface-eligible events (`user/message`, `assistant/message`,
//     `tool/result`, etc.): adds EstimateMessage / EstimateToolResult
//     tokens to messageTokens

import (
	"strings"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/llm/llm"
)

// ContextBreakdownState is the per-session fold state for
// contextBreakdown.
type ContextBreakdownState struct {
	SystemTokens  int `json:"systemTokens"`
	ToolsTokens   int `json:"toolsTokens"`
	MessageTokens int `json:"messageTokens"`
}

// ContextBreakdownView is the wire shape served to the client.
type ContextBreakdownView struct {
	SystemTokens  int `json:"systemTokens"`
	ToolsTokens   int `json:"toolsTokens"`
	MessageTokens int `json:"messageTokens"`
}

// ContextBreakdownProjectionDef returns the projection definition for
// `contextBreakdown`. The unit is registered on the
// session-projection registry by `Plugin.Apply`.
func ContextBreakdownProjectionDef() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "contextBreakdown",
		StateVersion: 2,
		Init: func(_ session.Header) any {
			return &ContextBreakdownState{}
		},
		Apply: applyContextBreakdown,
		View:  viewContextBreakdown,
	}
}

// applyContextBreakdown folds one event into the previous state.
// Returns the SAME *ContextBreakdownState reference when the event
// produces no change, so the registry's reference-equality gate
// suppresses view recomputation.
func applyContextBreakdown(state any, ev session.Event) any {
	st, ok := state.(*ContextBreakdownState)
	if !ok {
		return state
	}
	switch ev.Type {
	case "system/message":
		// system/message is the canonical dsh carrier for the system
		// prompt (packages/core/agent-loop/src/agent.ts:371). The
		// agent-loop emits it next to every request/header so the wire
		// shape stays clean for the front-end canonical-envelope
		// validator — dsh surface.ts:149 rejects header.system on
		// request/header. The fold pulls the text out of
		// data.message.content[*].text so the heuristic matches what
		// the model actually sees; an empty content array yields 0
		// tokens. The fold's reference-equality gate suppresses view
		// recomputation on no-op repeats (EstimateSystemTokens is O(1)).
		system := EstimateSystemTokens(systemMessageText(ev))
		if system == st.SystemTokens {
			return state
		}
		return &ContextBreakdownState{
			SystemTokens:  system,
			ToolsTokens:   st.ToolsTokens,
			MessageTokens: st.MessageTokens,
		}
	case "request/header":
		// request/header now carries ONLY the routing + tool catalog
		// (no header.system — see agent-loop/loop.go producer).
		// systemTokens rides on the system/message sibling emitted
		// right before this event.
		tools := requestHeaderToolsTokens(ev)
		if tools == st.ToolsTokens {
			return state
		}
		// Allocated anew: header changed, downstream listeners must
		// recompute.
		return &ContextBreakdownState{
			SystemTokens:  st.SystemTokens,
			ToolsTokens:   tools,
			MessageTokens: st.MessageTokens,
		}
	default:
		if isSurfaceReplace(ev) {
			// Replacement without a shadow-price claim preserves the
			// previous total (dsh parity). Return the same reference
			// so the drive's reference-equality gate suppresses view
			// work.
			return state
		}
		delta := estimateSurfaceDelta(ev)
		if delta == 0 {
			return state
		}
		return &ContextBreakdownState{
			SystemTokens:  st.SystemTokens,
			ToolsTokens:   st.ToolsTokens,
			MessageTokens: st.MessageTokens + delta,
		}
	}
}

// viewContextBreakdown serves the {systemTokens, toolsTokens,
// messageTokens} composition.
func viewContextBreakdown(state any) any {
	st, ok := state.(*ContextBreakdownState)
	if !ok {
		return nil
	}
	return ContextBreakdownView{
		SystemTokens:  st.SystemTokens,
		ToolsTokens:   st.ToolsTokens,
		MessageTokens: st.MessageTokens,
	}
}

// systemMessageText concatenates the text blocks out of one
// `system/message` event. The shape is
// {turn, step, message: llm.Message{id, role:"system", content:
// [{type:"text", text}, ...], source:{kind:"system-prompt"}}} (dsh 0.1.7
// V4; V3 used {kind:"plugin", plugin:"@deepseek-ai/dsh-system-prompt"} —
// only the text blocks are read here). Returns "" for missing payload or
// non-text content blocks
// (e.g. a future image-bearing system prompt).
func systemMessageText(ev session.Event) string {
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return ""
	}
	msg, ok := data["message"].(map[string]any)
	if !ok {
		return ""
	}
	blocks, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, raw := range blocks {
		bm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := bm["type"].(string); t != "text" {
			continue
		}
		if s, ok := bm["text"].(string); ok {
			b.WriteString(s)
		}
	}
	return b.String()
}

// requestHeaderToolsTokens reads the tool-schema size off a
// `request/header` event. The `request/header` wire shape no longer
// carries `header.system` (the front-end rejects it — dsh
// surface.ts:149); system tokens live on the sibling `system/message`
// event consumed by systemMessageText above.
func requestHeaderToolsTokens(ev session.Event) int {
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return 0
	}
	header, ok := data["header"].(map[string]any)
	if !ok {
		return 0
	}
	var tools []llm.ToolSchema
	if raw, ok := header["tools"].([]any); ok {
		for _, t := range raw {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			name, _ := tm["name"].(string)
			desc, _ := tm["description"].(string)
			// Parameters are losslessjson.Value; we just JSON-encode
			// the whole tool in the heuristic anyway, so we keep
			// the original map for EstimateToolsTokens below.
			tools = append(tools, llm.ToolSchema{Name: name, Description: desc, Parameters: tm["parameters"]})
		}
	}
	return EstimateToolsTokens(tools)
}

// isSurfaceReplace reports whether the event carries a compaction
// surface-replace marker.
func isSurfaceReplace(ev session.Event) bool {
	return ev.SurfaceOp.Replace
}

// estimateSurfaceDelta returns the heuristic token count contributed
// by one surface-eligible event. Returns 0 for non-surface events.
func estimateSurfaceDelta(ev session.Event) int {
	if !isSurfaceEligible(ev) {
		return 0
	}
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return 0
	}
	switch ev.Type {
	case "user/message":
		// The event data IS the user message (dsh deriveEventMessage:
		// user/message → event.data), not a {message} wrapper.
		msg, ok := decodeMessage(data)
		if !ok {
			return 0
		}
		return EstimateMessage(msg)
	case "assistant/message":
		msg, ok := decodeMessage(data["message"])
		if !ok {
			return 0
		}
		return EstimateMessage(msg)
	case "tool/result":
		// dsh shape: data.message is the ToolResultMessage wrapper.
		msg, ok := decodeMessage(data["message"])
		if !ok {
			return 0
		}
		return EstimateMessage(msg)
	default:
		return 0
	}
}

// isSurfaceEligible reports whether the event is part of the durable
// model-visible surface (the set of event types that can show up in
// `Session.SurfaceNodes`).
func isSurfaceEligible(ev session.Event) bool {
	switch ev.Type {
	case "user/message", "assistant/message", "tool/call", "tool/result":
		return true
	}
	return false
}

// decodeMessage decodes a losslessjson.Value map into an llm.Message.
// Returns (msg, true) on success; (zero, false) otherwise.
func decodeMessage(v any) (llm.Message, bool) {
	if v == nil {
		return llm.Message{}, false
	}
	raw, ok := v.(map[string]any)
	if !ok {
		return llm.Message{}, false
	}
	msg := llm.Message{
		ID:     strOr(raw["id"], ""),
		Role:   strOr(raw["role"], ""),
		Source: llm.Source{Kind: strOr(rawSourceKind(raw), "")},
	}
	if blocks, ok := raw["content"].([]any); ok {
		for _, b := range blocks {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			cb := llm.ContentBlock{Type: strOr(bm["type"], "")}
			cb.Text = strOr(bm["text"], "")
			cb.CallID = strOr(bm["id"], "")
			cb.CallName = strOr(bm["name"], "")
			cb.Arguments = strOr(bm["arguments"], "")
			cb.ToolCallID = strOr(bm["toolCallId"], "")
			cb.IsError, _ = bm["isError"].(bool)
			if inner, ok := bm["content"].([]any); ok {
				for _, ib := range inner {
					if ibm, ok := ib.(map[string]any); ok {
						icb := llm.ContentBlock{Type: strOr(ibm["type"], "")}
						icb.Text = strOr(ibm["text"], "")
						cb.Content = append(cb.Content, icb)
					}
				}
			}
			msg.Content = append(msg.Content, cb)
		}
	}
	return msg, true
}

func rawSourceKind(raw map[string]any) any {
	if src, ok := raw["source"].(map[string]any); ok {
		return src["kind"]
	}
	return nil
}

func strOr(v any, fallback string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fallback
}
