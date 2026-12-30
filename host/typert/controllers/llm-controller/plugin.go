// llm-controller: dsh @deepseek-ai/dsh-llm-models + llm-selectModel.
//
// Step 6 scope: relocate host/apiproxy/llm.go (llm.* + session.models +
// session.selectModel RPC methods) into this controller.
//
// session.modelCatalog now returns the dsh ModelCatalog wire shape
// (default + routableProviders + groups + failures) instead of the
// Phase-1 stub `{providers:[...]}`. The browser ModelDirectory syncInputs
// reads `.default`/`.routableProviders`/`.groups`/`.failures` and threw
// TypeError on the old shape, leaving the UI pinned at "正在加载模型…".
package llmcontroller

import (
	"context"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	agentdefaultmodel "go-harness/core/agent-default-model"
	"go-harness/core/session"
	gateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
)

// SessionModelSelectionEventType is the durable session-log event the
// browser's modelSelection projection fold unit consumes (see
// core/agent/model-selection-projection.go). Without this event the
// fold unit never observes the user's pick — `projected.next` stays
// null and the composer trigger keeps showing the previous default.
const SessionModelSelectionEventType = "model/selection"

// ServiceName is declared in doc.go.

// Controller wires llm-controller.
type Controller struct {
	ctx          *cordis.Context
	gateway      *gateway.Gateway
	llmrt        *llm.LlmRuntime
	reg          *agent.AgentRegistry
	sessions     *session.Store
	defaultModel *agentdefaultmodel.Service
}

func init() { loader.Register("llm-controller", Plugin()) }

// Plugin builds llm-controller.
func Plugin() *cordis.Plugin {
	return &cordisPlugin{
		Name:   "llm-controller",
		Inject: []string{"typertGateway", "llm", "agents", "sessions", "agentDefaultModel"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return errLLMMissing("typertGateway")
			}
			c := &Controller{ctx: ctx, gateway: g}
			if rt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm"); ok {
				c.llmrt = rt
			}
			if reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents"); ok {
				c.reg = reg
			}
			if st, ok := cordis.GetAs[*session.Store](ctx, "sessions"); ok {
				c.sessions = st
			}
			// Optional: a deployment without agent-default-model still
			// serves the catalog (default becomes the first routable
			// model's selection — see handleSessionModelCatalog).
			if dm, ok := cordis.GetAs[*agentdefaultmodel.Service](ctx, "agentDefaultModel"); ok {
				c.defaultModel = dm
			}
			c.registerMethods()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

// Typed request structs (gateway.RegisterTyped[T] consumers).
// DecodeEnvelope tries {args:{request:{...}}} first, then top-level —
// both shapes must satisfy the same struct, so json tags stay aligned
// with the dsh zod schema. All 7 empty-payload handlers share one
// `llmReq` struct; only session.selectModel carries fields.
type llmReq struct{}

// llmDiscoverModelsReq: dsh llm.discoverModels(settingsNs, request). The
// request fields arrive in the `request` envelope; DecodeEnvelope decodes
// the sibling settingsNs first and the request on top.
type llmDiscoverModelsReq struct {
	SettingsNs string `json:"settingsNs"`
	llm.ModelDiscoveryRequest
}

type sessionSelectModelReq struct {
	SessionID       string `json:"sessionId"`
	SessionOnly     bool   `json:"sessionOnly,omitempty"`
	InheritDefault  bool   `json:"inheritDefault,omitempty"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

// registerMethods binds llm.* and session.models RPC handlers.
// Phase 3 #6: every handler now goes through gateway.RegisterTyped[T]
// (shared empty llmReq for the 7 no-payload stubs + sessionSelectModelReq
// for session.selectModel).
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[llmReq](g, "llm.models", c.handleModels)
	gateway.RegisterTyped[llmReq](g, "llm.providers", c.handleProviders)
	gateway.RegisterTyped[llmDiscoverModelsReq](g, "llm.discoverModels", c.handleDiscoverModels)
	gateway.RegisterTyped[llmReq](g, "llm.selectModel", c.handleSelectModel)
	gateway.RegisterTyped[llmReq](g, "session.models", c.handleSessionModels)
	gateway.RegisterTyped[llmReq](g, "session.modelCatalog", c.handleSessionModelCatalog)
	gateway.RegisterTyped[sessionSelectModelReq](g, "session.selectModel", c.handleSessionSelectModel)
	// Slash-form aliases (dotted form is the dsh contract; slash-form is what
	// the web-dist /api/ RPC router calls in go-harness's Typert envelope).
	gateway.RegisterTyped[llmReq](g, "llm/listModels", c.handleModels)
	gateway.RegisterTyped[llmReq](g, "llm/listProviders", c.handleProviders)
	gateway.RegisterTyped[llmReq](g, "llm/listConfigurableProviders", c.handleConfigurableProviders)
	gateway.RegisterTyped[llmDiscoverModelsReq](g, "llm/discoverModels", c.handleDiscoverModels)
	gateway.RegisterTyped[llmReq](g, "llm/selectModel", c.handleSelectModel)
}

// handleModels lists every model from every registered adapter.
func (c *Controller) handleModels(_ *cordis.Context, _ llmReq) (any, *gateway.RpcError) {
	if c.llmrt == nil {
		return []any{}, nil
	}
	out := []any{}
	for _, p := range c.llmrt.ListProviders() {
		ms, err := c.llmrt.ListModels(context.Background(), p.ID)
		if err != nil {
			continue
		}
		for _, m := range ms {
			out = append(out, map[string]any{
				"provider":     p.ID,
				"providerName": p.Name,
				"id":           m.ID,
				"name":         m.Name,
				"description":  m.Description,
			})
		}
	}
	return out, nil
}

// handleProviders returns the dsh LlmProviderInfo shape: {id, name} per
// registered provider route. Configurable-provider metadata lives on
// handleConfigurableProviders; this endpoint never carries settingsNs /
// settingsPath (matches dsh).
func (c *Controller) handleProviders(_ *cordis.Context, _ llmReq) (any, *gateway.RpcError) {
	if c.llmrt == nil {
		return []any{}, nil
	}
	providers := c.llmrt.ListProviders()
	out := make([]map[string]any, 0, len(providers))
	for _, p := range providers {
		out = append(out, map[string]any{
			"id":   p.ID,
			"name": p.Name,
		})
	}
	return out, nil
}

// handleConfigurableProviders returns the dsh LlmConfigurableProvider
// shape: {provider, displayName, settingsNs, settingsPath, declared?}
// per registered configurable provider. The frontend's joinProviderDirectory
// joins this with listProviders to render the Models page; dormant routes
// appear here without appearing in listProviders.
func (c *Controller) handleConfigurableProviders(_ *cordis.Context, _ llmReq) (any, *gateway.RpcError) {
	if c.llmrt == nil {
		return []any{}, nil
	}
	entries := c.llmrt.ListConfigurableProviders()
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"provider":     e.Provider,
			"displayName":  e.DisplayName,
			"settingsNs":   e.SettingsNs,
			"settingsPath": append([]string{}, e.SettingsPath...),
			"declared":     e.Declared,
		})
	}
	return out, nil
}

// handleDiscoverModels lists the models a provider settings namespace can
// offer (dsh LlmRuntime.discoverModels): the Models page "fetch models"
// action. Every failure is llm/model-discovery-rejected carrying the
// namespace and the probed baseURL, as in dsh.
func (c *Controller) handleDiscoverModels(_ *cordis.Context, req llmDiscoverModelsReq) (any, *gateway.RpcError) {
	reject := func(msg string) *gateway.RpcError {
		details := map[string]any{"settingsNs": req.SettingsNs}
		if req.BaseURL != "" {
			details["baseURL"] = req.BaseURL
		}
		return gateway.RpcErr("llm/model-discovery-rejected", msg, details)
	}
	if c.llmrt == nil {
		return nil, reject("no llm runtime is mounted")
	}
	// Unary handlers carry no request cancellation; bound the probe instead.
	callCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	models, err := c.llmrt.DiscoverModels(callCtx, req.SettingsNs, req.ModelDiscoveryRequest)
	if err != nil {
		return nil, reject(err.Error())
	}
	return models, nil
}

// handleSelectModel writes the default selection for new agents. Stub:
// runtime doesn't track a process-wide default in go-harness (each agent
// declares its own provider/model at create time).
func (c *Controller) handleSelectModel(_ *cordis.Context, _ llmReq) (any, *gateway.RpcError) {
	return map[string]any{"selected": false}, nil
}

// handleSessionModels returns the session-scoped model catalog. Stub:
// session-scoped catalog is the same as the global catalog at this point.
func (c *Controller) handleSessionModels(_ *cordis.Context, _ llmReq) (any, *gateway.RpcError) {
	return c.handleModels(nil, llmReq{})
}

// emptyModelCatalog is the dsh ModelCatalog shape with empty arrays —
// returned when no LLM runtime is mounted so the front-end's syncInputs
// (web-frontend/packages/client/ui-model-selection/src/client/directory.ts)
// can read `.default`/`.routableProviders`/`.groups`/`.failures` without
// a TypeError. Before this fix, the stub returned `{providers:[...]}` and
// directory.ts threw on `current.provider`, pinning the UI at
// "正在加载模型…".
func emptyModelCatalog() map[string]any {
	return map[string]any{
		"default":           map[string]any{"provider": "", "model": ""},
		"routableProviders": []string{},
		"groups":            []any{},
		"failures":          []any{},
	}
}

// handleSessionModelCatalog returns the full dsh ModelCatalog wire shape:
//   - default       : deployment's current default selection (read live from
//     agent-default-model; same fallback as the session controller)
//   - routableProviders : provider ids with at least one advertised model
//   - groups        : [{id, name, models:[{id, name, description?, reasoning?}]}]
//   - failures      : [{id, name, message}] for adapters whose listModels threw
//
// Each model's `reasoning` is populated from
// llm.LlmRuntime.ResolveModelInfo, which carries the adapter-owned
// effort list (dsh ModelReasoning / ModelReasoningEffortInfo).
func (c *Controller) handleSessionModelCatalog(_ *cordis.Context, _ llmReq) (any, *gateway.RpcError) {
	if c.llmrt == nil {
		return emptyModelCatalog(), nil
	}
	providers := c.llmrt.ListProviders()
	routable := make([]string, 0, len(providers))
	for _, p := range providers {
		routable = append(routable, p.ID)
	}

	groups := make([]any, 0, len(providers))
	failures := make([]any, 0)
	for _, p := range providers {
		ms, err := c.llmrt.ListModels(context.Background(), p.ID)
		if err != nil {
			failures = append(failures, map[string]any{
				"id":      p.ID,
				"name":    p.Name,
				"message": err.Error(),
			})
			continue
		}
		models := make([]map[string]any, 0, len(ms))
		for _, m := range ms {
			entry := map[string]any{
				"id":   m.ID,
				"name": m.Name,
			}
			if m.Description != "" {
				entry["description"] = m.Description
			}
			// Resolve reasoning per model (advisory, not request-routing).
			// ResolveModelInfo accepts unlisted models by id; we already
			// have id from ListModels so this should not throw.
			if reasoningForModel(c.llmrt, p.ID, m.ID) != nil {
				entry["reasoning"] = reasoningForModel(c.llmrt, p.ID, m.ID)
			}
			models = append(models, entry)
		}
		// dsh filters empty groups out (buildModelCatalog catalog.ts:64);
		// mirror that so the front-end's "any model?" check still passes.
		if len(models) == 0 {
			continue
		}
		groups = append(groups, map[string]any{
			"id":     p.ID,
			"name":   p.Name,
			"models": models,
		})
	}

	sel := c.defaultModel.SessionDefault()
	def := map[string]any{"provider": sel.Provider, "model": sel.Model}
	if sel.ReasoningEffort != "" {
		def["reasoningEffort"] = sel.ReasoningEffort
	}

	return map[string]any{
		"default":           def,
		"routableProviders": routable,
		"groups":            groups,
		"failures":          failures,
	}, nil
}

// handleSessionSelectModel updates the live selection and appends the
// session override. Unless sessionOnly, also try to save the user default.
func (c *Controller) handleSessionSelectModel(_ *cordis.Context, req sessionSelectModelReq) (any, *gateway.RpcError) {
	if req.SessionID == "" {
		return nil, &gateway.RpcError{Code: gateway.CodeBadRequest, Message: "session.selectModel: sessionId required"}
	}
	if req.InheritDefault && req.SessionOnly {
		if c.sessions == nil {
			return nil, gateway.RpcErr("session/not-found", "open the session before changing its model", nil)
		}
		sess := lookupSessionForSelectModel(c.sessions, req.SessionID)
		if sess == nil {
			return nil, gateway.RpcErr("session/not-found", "open the session before changing its model", nil)
		}
		if c.reg != nil {
			if a, ok := c.reg.Get(req.SessionID); ok && a.Selection() != nil {
				a.Selection().Reset()
			}
		}
		sess.Append(SessionModelSelectionEventType, map[string]any{"inheritDefault": true})
		return map[string]any{"selected": nil, "persisted": false}, nil
	}
	if req.Provider == "" || req.Model == "" {
		return nil, &gateway.RpcError{Code: gateway.CodeBadRequest, Message: "session.selectModel: provider and model required"}
	}
	if c.llmrt == nil {
		return nil, &gateway.RpcError{Code: gateway.CodeInternal, Message: "llm runtime is absent"}
	}
	if req.SessionOnly && (c.sessions == nil || lookupSessionForSelectModel(c.sessions, req.SessionID) == nil) {
		return nil, gateway.RpcErr("session/not-found", "open the session before changing its model", nil)
	}
	resolved, err := c.llmrt.ResolveModelInfo(context.Background(), req.Provider, req.Model)
	if err != nil {
		return nil, &gateway.RpcError{Code: "session/model-unavailable", Message: err.Error()}
	}
	selected := agentdefaultmodel.Selection{
		Provider:        resolved.Provider,
		Model:           resolved.ID,
		ReasoningEffort: req.ReasoningEffort,
	}
	persisted := false
	if !req.SessionOnly && c.defaultModel != nil {
		if err := c.defaultModel.SaveSelection(selected); err != nil {
			c.ctx.Logger().Warn("session.selectModel: default not saved", "error", err.Error())
		} else {
			persisted = true
		}
	}
	// Notify the live agent of the explicit pick so the very next turn
	// routes through the new provider/model. The factory's
	// installModelSelection hook reads ref.Current() each turn; the
	// session-controller has already swapped the fallback to a
	// settings-live getter so the next turn would also see the new
	// default through that path. ref.Set makes the pick sticky and
	// explicit (dsh selection.current:1 — picked wins over both fallback
	// tiers), which matters when the live agent persists past a settings
	// reload or when the deployment's settings provider is unmounted.
	// A cold/non-live agent (session adopted from persistence without a
	// registry entry) skips this — the next session.prompt that materializes
	// the agent picks the new default through the live fallback.
	if c.reg != nil {
		if a, ok := c.reg.Get(req.SessionID); ok {
			if ref := a.Selection(); ref != nil {
				ref.Set(agent.ModelSelection{
					Provider:        selected.Provider,
					Model:           selected.Model,
					ReasoningEffort: selected.ReasoningEffort,
				})
			}
		}
	}
	// Append a model/selection event so the modelSelection fold unit
	// (core/agent/model-selection-projection.go) sees the pick. The
	// registry's broadcaster pushes a session/projection frame to every
	// follow/control consumer, which lets the browser ModelDirectory
	// observe `projected.next` and the trigger display the chosen model
	// without a page reload — see docs/diagnostics/2026-09-model-loading.md.
	//
	// Look the session up via the sessions store (not the agent
	// registry): the registry is only populated by session.create /
	// subagent-spawn flows. A session adopted from persistence (cold
	// list / follow / resume) is materialized into the live store
	// without an agent — its handleEvent would still observe the model
	// pick the same way because both paths share the session log.
	//
	// Fallback: if even the live store has no row (a deleted session),
	// the default persists and the next modelCatalog reflects it, but
	// the live trigger won't update this turn — the user gets a stale
	// label on a closed session anyway, so a log line suffices.
	if c.sessions != nil {
		sess := lookupSessionForSelectModel(c.sessions, req.SessionID)
		if sess != nil {
			payload := map[string]any{
				"provider": selected.Provider,
				"model":    selected.Model,
			}
			if selected.ReasoningEffort != "" {
				payload["reasoningEffort"] = selected.ReasoningEffort
			}
			sess.Append(SessionModelSelectionEventType, payload)
		} else {
			c.ctx.Logger().Warn("session.selectModel: session not in live store; default persisted only",
				"sessionId", req.SessionID)
		}
	}
	// dsh SessionSelectModelValue wire shape (api/session-controller/src/types.ts:274-276):
	//   { selected: ModelSelection }. The browser's ModelDirectory.select only
	// checks `result.ok`, but we still return the normalized ModelSelection so
	// future consumers (e.g. tests, telemetry) read the canonical value.
	selectedView := map[string]any{
		"provider": selected.Provider,
		"model":    selected.Model,
	}
	if selected.ReasoningEffort != "" {
		selectedView["reasoningEffort"] = selected.ReasoningEffort
	}
	return map[string]any{
		"selected":  selectedView,
		"persisted": persisted,
	}, nil
}

func errLLMMissing(name string) error {
	return &llmMissingErr{name: name}
}

type llmMissingErr struct{ name string }

func (e *llmMissingErr) Error() string {
	return "llm-controller: required cordis service missing: " + e.name
}

// reasoningForModel resolves the dsh ModelReasoning wire shape for one
// provider/model route, or nil when the adapter exposes no selectable
// efforts. Centralized so handleSessionModelCatalog stays readable.
// lookupSessionForSelectModel finds the live session row whose
// model/selection event is the canonical source for the projection
// fold unit. We try the live store first; that is what session.create
// populates and what session/follow materializes from persistence.
// A session already in persistence but never adopted into the live
// store (rare — only happens mid-restart) cannot receive the event,
// but the next modelCatalog will still surface the persisted default.
func lookupSessionForSelectModel(store *session.Store, id string) *session.Session {
	if store == nil || id == "" {
		return nil
	}
	if sess, ok := store.Get(id); ok {
		return sess
	}
	return nil
}
func reasoningForModel(rt *llm.LlmRuntime, provider, model string) map[string]any {
	if rt == nil {
		return nil
	}
	resolved, err := rt.ResolveModelInfo(context.Background(), provider, model)
	if err != nil || resolved.Reasoning == nil || len(resolved.Reasoning.Efforts) == 0 {
		return nil
	}
	efforts := make([]map[string]any, 0, len(resolved.Reasoning.Efforts))
	for _, e := range resolved.Reasoning.Efforts {
		ee := map[string]any{"id": e.ID, "name": e.Name}
		if e.Description != "" {
			ee["description"] = e.Description
		}
		efforts = append(efforts, ee)
	}
	out := map[string]any{"efforts": efforts}
	if resolved.Reasoning.DefaultEffort != "" {
		out["defaultEffort"] = resolved.Reasoning.DefaultEffort
	}
	return out
}

// cordisPlugin alias to avoid stuttering with the local Plugin symbol.
type cordisPlugin = cordis.Plugin
