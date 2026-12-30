// subagent-controller: dsh @deepseek-ai/dsh-api-subagent-controller (the
// controller counterpart of the host-plane dsh-subagent service).
//
// Step 6 scope: relocate host/apiproxy/subagents.go (RPC methods +
// subagent ownership helpers) into this controller.
package subagentcontroller

import (
	"errors"
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	subagentsvc "go-harness/core/subagent"
	gateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
)

// ServiceName is declared in doc.go.

// Controller owns subagent-controller's dependencies.
type Controller struct {
	ctx         *cordis.Context
	gateway     *gateway.Gateway
	agents      *agent.AgentRegistry
	sessions    *session.Store
	persistence *persistence.Store
	subs        *subagentsvc.Runtime
}

func init() { loader.Register("subagent-controller", Plugin()) }

// Plugin builds the subagent controller.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "subagent-controller",
		Inject: []string{"typertGateway", "subagents", "sessions", "agents"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return missingErr("typertGateway")
			}
			c := &Controller{
				ctx:      ctx,
				gateway:  g,
				sessions: getStore(ctx),
				agents:   getAgents(ctx),
			}
			if subs, ok := cordis.GetAs[*subagentsvc.Runtime](ctx, "subagents"); ok {
				c.subs = subs
			}
			if pst, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence"); ok {
				c.persistence = pst
			}
			c.registerMethods()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

func getStore(ctx *cordis.Context) *session.Store {
	s, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	return s
}

func getAgents(ctx *cordis.Context) *agent.AgentRegistry {
	a, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	return a
}

// Typed request structs (gateway.RegisterTyped[T] consumers).
// DecodeEnvelope tries {args:{request:{...}}} first, then top-level —
// both shapes must satisfy the same struct, so json tags stay aligned
// with the dsh zod schema (control.ts CONTROL_ID_SCHEMAS).
type subagentListReq struct {
	ParentSessionID string `json:"parentSessionId"`
}

type subagentHistoryReq struct {
	ParentSessionID string `json:"parentSessionId"`
	ChildSessionID  string `json:"childSessionId"`
	Mode            string `json:"mode"`
	BeforeSeq       *int64 `json:"beforeSeq"`
	MaxMessages     *int   `json:"maxMessages"`
}

type subagentPromptReq struct {
	// RequestID is the client-minted identity persisted as the accepted
	// message's source.rpcId (dsh SubagentPromptRequestId).
	RequestID       string             `json:"requestId"`
	ParentSessionID string             `json:"parentSessionId"`
	ChildSessionID  string             `json:"childSessionId"`
	Mode            string             `json:"mode"`
	Content         []llm.ContentBlock `json:"content"`
	ClientTimeZone  string             `json:"clientTimeZone"`
	// Delivery is "queue" (a later turn) or "steer" (the nearest step).
	Delivery string `json:"delivery"`
}

type subagentInterruptReq struct {
	ParentSessionID string `json:"parentSessionId"`
	ChildSessionID  string `json:"childSessionId"`
	Mode            string `json:"mode"`
}

// registerMethods binds subagents/* RPC handlers.
// Phase 3 #2: all 4 handlers now go through gateway.RegisterTyped[T],
// which auto-decodes the {args:{request:{...}}} envelope + top-level
// fallback (mirroring the Phase 3 #1 settings migration).
//
// Wire names use the dsh Typert `<namespace>/<method>` convention with
// the plural `subagents` namespace — the SubagentRuntime Cordis service
// is bound under the `subagents` key (dsh SubagentRuntime extends
// TypertRemoteService with serviceKey='subagents'), and the upstream
// @Remote decorator names match. The slash form is the canonical wire
// name; the apiproxy Register alias also accepts dot form for legacy
// callers, so the front-end web-dist bundle (which posts `/api/subagents/list`)
// lands on the same handler.
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[subagentListReq](g, "subagents/list", c.handleList)
	gateway.RegisterTyped[subagentHistoryReq](g, "subagents/history", c.handleHistory)
	gateway.RegisterTyped[subagentPromptReq](g, "subagents/prompt", c.handlePrompt)
	gateway.RegisterTyped[subagentInterruptReq](g, "subagents/interruptByParent", c.handleInterrupt)
}

// handleList returns the subagent catalog for the given parent session.
// Wire shape mirrors dsh SubagentCatalog (control-types.ts): the durable
// listing plus the parent-available hint. Each row carries live Agent
// activity for child entries so the browser can light the running dot.
func (c *Controller) handleList(_ *cordis.Context, req subagentListReq) (any, *gateway.RpcError) {
	if c.subs == nil {
		return nil, absent()
	}
	children, err := c.subs.ListChildren(req.ParentSessionID)
	if err != nil {
		return nil, gateway.RpcErr("gateway/internal", err.Error(), map[string]any{"parentSessionId": req.ParentSessionID})
	}
	rows := make([]map[string]any, 0, len(children))
	for _, entry := range children {
		var row map[string]any
		if entry.Kind == "child" {
			// dsh canonical (subagent/subagent/src/control-types.ts:33-78):
			// activity is 'running' | 'inactive' (NOT 'idle').
			//
			// The single source of truth for activity is the live agent
			// registry: a child is "running" only when its Agent exists
			// AND its Status() reports "running". The store-presence
			// heuristic in core/subagent/list.go (entry.Activity) is
			// NOT consulted because the session stays in the live store
			// after the agent is disposed (one-shot subagent teardown:
			// core/subagent/continuation.go:942 calls agents.Dispose
			// but does not dispose the session). With the old logic,
			// a finished subagent child would still return
			// activity="running" — the FE's dropdown then showed
			// "正在运行" forever (switching away and back didn't help
			// because refreshSubagents re-pulled the same stale value).
			//
			// Any legacy "" / "idle" string from old runtime paths is
			// treated identically to "inactive".
			activity := "inactive"
			if live, ok := c.agents.Get(entry.ID); ok && live.Status() == "running" {
				activity = "running"
			}
			row = map[string]any{
				"kind": "child", "id": entry.ID, "mode": entry.Mode,
				"activity": activity, "hasChildren": entry.HasChildren,
			}
			if entry.Mode == subagentsvc.DescriptorModeOneShot {
				if entry.Label != "" {
					row["label"] = entry.Label
				}
			} else {
				row["label"] = entry.Label
			}
		} else {
			row = map[string]any{"kind": "diagnostic", "id": entry.ID, "reason": entry.Reason}
		}
		rows = append(rows, row)
	}
	_, parentAvailable := c.agents.Get(req.ParentSessionID)
	return map[string]any{"entries": rows, "parentAvailable": parentAvailable}, nil
}

// handleHistory returns one subagent's transcript page after verifying the
// child is still owned by the named parent (dsh subagent.history).
func (c *Controller) handleHistory(_ *cordis.Context, req subagentHistoryReq) (any, *gateway.RpcError) {
	if c.subs == nil {
		return nil, absent()
	}
	children, err := c.subs.ListChildren(req.ParentSessionID)
	if err != nil {
		return nil, gateway.RpcErr("gateway/internal", err.Error(), map[string]any{"parentSessionId": req.ParentSessionID})
	}
	var matched *subagentsvc.SubagentListEntry
	for i := range children {
		if children[i].ID == req.ChildSessionID {
			matched = &children[i]
			break
		}
	}
	if matched == nil || (matched.Kind == "child" && matched.Mode != req.Mode) {
		return nil, gateway.RpcErr("subagent/not-found",
			"child session is not a "+req.Mode+" direct child of "+req.ParentSessionID,
			map[string]any{"parentSessionId": req.ParentSessionID, "childSessionId": req.ChildSessionID})
	}
	if matched.Kind == "diagnostic" {
		return nil, gateway.RpcErr("subagent/catalog-diagnostic",
			"subagent "+req.ChildSessionID+" is "+matched.Reason,
			map[string]any{"parentSessionId": req.ParentSessionID, "childSessionId": req.ChildSessionID, "reason": matched.Reason})
	}
	// Read the child's session events (live store preferred, persistence fallback)
	// and return them as a message-aligned page that mirrors the dsh wire shape.
	header, events := c.childTranscript(req.ChildSessionID)
	if header.ParentSession != req.ParentSessionID {
		return nil, gateway.RpcErr("subagent/unauthorized",
			"subagent parent changed during history read",
			map[string]any{"childSessionId": req.ChildSessionID})
	}
	page, hasMore := paginateSubagentHistory(events, req.BeforeSeq, req.MaxMessages)
	entries := make([]map[string]any, 0, len(page))
	for _, ev := range page {
		entries = append(entries, map[string]any{"event": ev})
	}
	return map[string]any{"events": entries, "hasMore": hasMore}, nil
}

// childTranscript returns the child's header + event log via the live
// session store or, for cold records, the persistence layer. The Go port
// has no apiproxy-style `subagent.history` event-page implementation yet,
// so this surfaces the same `(header, events)` shape that the apiproxy
// answers with once the page lands.
func (c *Controller) childTranscript(childID string) (session.Header, []session.Event) {
	if c.sessions == nil {
		return session.Header{}, nil
	}
	if attached, ok := c.sessions.Get(childID); ok {
		return attached.Header(), attached.Events()
	}
	if c.persistence != nil {
		if loaded, err := c.persistence.Load(childID); err == nil {
			return loaded.Header(), loaded.Events()
		}
	}
	return session.Header{}, nil
}

// handlePrompt sends a follow-up prompt to a continuable subagent through
// its exact live direct parent. The catalog is verified up front so the
// closed union's address-validation failure (`subagent-not-found`) fires
// before any delivery attempt — wirecheck and the browser both expect this
// ordering (dsh subagent.prompt).
func (c *Controller) handlePrompt(_ *cordis.Context, req subagentPromptReq) (any, *gateway.RpcError) {
	if c.subs == nil {
		return nil, absent()
	}
	// dsh validateControlRequest('subagent.prompt'): ids non-empty, mode
	// continuable, delivery queue|steer.
	if req.ParentSessionID == "" || req.ChildSessionID == "" || req.Mode != "continuable" ||
		(req.Delivery != "queue" && req.Delivery != "steer") {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "invalid payload for subagent.prompt",
			map[string]any{"issues": []any{}})
	}
	if req.ClientTimeZone != "" && !validClientTimeZone(req.ClientTimeZone) {
		return nil, gateway.RpcErr("subagent/invalid-time-zone",
			"clientTimeZone must be UTC or a valid IANA Area/Location name",
			map[string]any{"value": req.ClientTimeZone})
	}
	parent, ok := c.agents.Get(req.ParentSessionID)
	if !ok {
		return nil, gateway.RpcErr("subagent/parent-unavailable",
			"parent session "+req.ParentSessionID+" is not live",
			map[string]any{"parentSessionId": req.ParentSessionID})
	}
	if err := c.verifyCatalogChild(req.ParentSessionID, req.ChildSessionID, req.Mode); err != nil {
		return nil, err
	}
	source := llm.Source{Kind: llm.SourceUser, RpcID: req.RequestID}
	if req.ClientTimeZone != "" {
		source.ClientTimeZone = req.ClientTimeZone
	}
	messageID, err := c.subs.Followup(parent, req.ChildSessionID, req.Content, subagentsvc.SubagentFollowupOptions{
		Source:   source,
		Signal:   nil,
		Delivery: req.Delivery,
	})
	if err != nil {
		return nil, subagentPromptError(req.ChildSessionID, err)
	}
	return map[string]any{"messageId": messageID}, nil
}

// verifyCatalogChild checks (parentSessionId, childSessionId, mode) against
// the live direct-children listing — same shape as apiproxy catalogChild.
// A child the catalog cannot confirm raises `subagent-not-found` with the
// addressing fields in details; a diagnostic row raises the catalog's own
// `subagent-catalog-diagnostic` code.
func (c *Controller) verifyCatalogChild(parentSessionID, childSessionID, mode string) *gateway.RpcError {
	children, err := c.subs.ListChildren(parentSessionID)
	if err != nil {
		return gateway.RpcErr("gateway/internal", err.Error(),
			map[string]any{"parentSessionId": parentSessionID})
	}
	var matched *subagentsvc.SubagentListEntry
	for i := range children {
		if children[i].ID == childSessionID {
			matched = &children[i]
			break
		}
	}
	if matched == nil || (matched.Kind == "child" && matched.Mode != mode) {
		return gateway.RpcErr("subagent/not-found",
			"session "+childSessionID+" is not a "+mode+" direct child of "+parentSessionID,
			map[string]any{"parentSessionId": parentSessionID, "childSessionId": childSessionID})
	}
	if matched.Kind == "diagnostic" {
		return gateway.RpcErr("subagent/catalog-diagnostic",
			"subagent "+childSessionID+" is "+matched.Reason,
			map[string]any{"parentSessionId": parentSessionID, "childSessionId": childSessionID, "reason": matched.Reason})
	}
	return nil
}

// handleInterrupt cancels a running subagent under the durable parent
// address. Tolerates absent targets (no-op) so the fire-and-return Stop
// UX stays decoupled from the live Activation (dsh subagent.interrupt).
func (c *Controller) handleInterrupt(_ *cordis.Context, req subagentInterruptReq) (any, *gateway.RpcError) {
	if c.subs == nil {
		return nil, absent()
	}
	err := c.subs.Interrupt(req.ChildSessionID, subagentsvc.SubagentInterruptAuthority{Kind: "user", ParentSessionID: req.ParentSessionID})
	if err != nil {
		var se *subagentsvc.SubagentError
		if errors.As(err, &se) && se.Code == subagentsvc.ErrUnauthorized {
			return nil, gateway.RpcErr("subagent/unauthorized",
				"subagent does not belong to this parent",
				map[string]any{"childSessionId": req.ChildSessionID})
		}
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	return map[string]any{"accepted": true}, nil
}

// subagentPromptError maps continuation admission failures onto the dsh
// closed-union error vocabulary without leaking provider details.
func subagentPromptError(childSessionID string, err error) *gateway.RpcError {
	var se *subagentsvc.SubagentError
	if !errors.As(err, &se) {
		return gateway.RpcErr("gateway/internal", err.Error(), map[string]any{"childSessionId": childSessionID})
	}
	switch se.Code {
	case subagentsvc.ErrNotResumable:
		return gateway.RpcErr("subagent/not-resumable", "subagent cannot be resumed",
			map[string]any{"childSessionId": childSessionID})
	case subagentsvc.ErrUnauthorized:
		return gateway.RpcErr("subagent/unauthorized", "subagent does not belong to this parent",
			map[string]any{"childSessionId": childSessionID})
	case subagentsvc.ErrDraining, subagentsvc.ErrActivationClosing,
		subagentsvc.ErrContinuationUnavailable, subagentsvc.ErrPersistenceUnavailable:
		return gateway.RpcErr("subagent/delivery-unavailable", "subagent follow-up is temporarily unavailable",
			map[string]any{"childSessionId": childSessionID})
	default:
		return gateway.RpcErr("gateway/internal", err.Error(), map[string]any{"childSessionId": childSessionID})
	}
}

// paginateSubagentHistory serves one detached message-aligned page:
// a suffix of at most maxMessages message events (default 50).
func paginateSubagentHistory(events []session.Event, beforeSeq *int64, maxMessages *int) ([]session.Event, bool) {
	limit := 50
	if maxMessages != nil && *maxMessages > 0 {
		limit = *maxMessages
	}
	end := len(events)
	if beforeSeq != nil {
		end = 0
		for i, ev := range events {
			if ev.Seq >= *beforeSeq {
				break
			}
			end = i + 1
		}
	}
	count := 0
	start := end
	seenMessage := false
	for i := end - 1; i >= 0; i-- {
		if isMessageEvent(events[i].Type) {
			seenMessage = true
			count++
		}
		if count == limit {
			start = i
			break
		}
		if i == 0 {
			start = 0
		}
	}
	if !seenMessage {
		return events[:end], false
	}
	hasMore := start > 0
	return events[start:end], hasMore
}

func isMessageEvent(typ string) bool {
	switch typ {
	case "user/message", "assistant/message", "tool/result":
		return true
	}
	return false
}

// validClientTimeZone accepts UTC or an IANA Area/Location shape (dsh
// canonicalClientTimeZone's accepted surface; the full IANA table is not
// bundled).
func validClientTimeZone(tz string) bool {
	if tz == "UTC" {
		return true
	}
	parts := strings.Split(tz, "/")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '+') { //nolint:staticcheck
				return false
			}
		}
	}
	return true
}

func absent() *gateway.RpcError {
	return gateway.NewRpcError(gateway.CodeInternal, "subagent runtime is not mounted")
}

func missingErr(name string) error {
	return fmt.Errorf("subagent-controller: required cordis service missing: %s", name)
}
