package agent

import (
	"encoding/json"
	"sync"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/util/losslessjson"
)

// ModelSelection is the complete provider, model, and optional reasoning
// effort selected for one live Agent (dsh ModelSelection).
type ModelSelection struct {
	Provider        string
	Model           string
	ReasoningEffort string
}

// ModelSelectionRef couples a mutable, front-end-owned model selection to an
// Agent's request routing (dsh ModelSelectionRef + installModelSelection).
//
// Go adaptation: the dsh version also snapshots the selection into an
// `assembled` slot so an asynchronous prompt assembly and the request step
// cannot split across a concurrent switch. go-harness runs one step
// synchronously on a single goroutine (Assemble → build options → agent/request
// waterfall), so the request listener applies Current() directly. The dsh
// `{{model}}` prompt-variable half is also deferred: go-harness has no persona
// template consuming request variables yet.
//
// A pick is sticky: it stays Current() until replaced. On a fresh ref
// (reconnect, resume) Current() derives from the durable last request/header,
// then the creation options — so an unset ref still routes correctly.
type ModelSelectionRef struct {
	mu       sync.Mutex
	picked   *ModelSelection
	fallback func() ModelSelection
}

// NewModelSelectionRef builds a ref whose unset state derives from a's durable
// last request/header, then its creation options. This is the legacy two-tier
// chain; callers that can inject a settings-live getter should use
// NewModelSelectionRefWithLiveDefault instead.
func NewModelSelectionRef(a Agent) *ModelSelectionRef {
	return NewModelSelectionRefWithLiveDefault(a, nil)
}

// NewModelSelectionRefWithLiveDefault builds a ref whose unset state derives
// from a chain of fallbacks tried in order (dsh selection.current):
//
//  1. The session's last logged request/header — rehydrates a cold-resumed
//     session to the model that drove its most recent turn.
//  2. liveDefault() — the live settings default, injected by the host layer
//     (dsh selection.current:3 — always-fresh; reflects session.selectModel
//     writes and direct YAML edits).
//  3. a's creation options — the legacy "frozen at create" default. Final
//     tier so a deployment without settings or a session that predates the
//     live-default seam still routes correctly.
//
// liveDefault may be nil; the chain degrades to the legacy two-tier behavior.
func NewModelSelectionRefWithLiveDefault(a Agent, liveDefault func() (provider, model, effort string, ok bool)) *ModelSelectionRef {
	return &ModelSelectionRef{fallback: func() ModelSelection {
		if p, m, e, ok := FoldLastRequestConfig(a.Session()); ok {
			return ModelSelection{Provider: p, Model: m, ReasoningEffort: e}
		}
		if liveDefault != nil {
			if p, m, e, ok := liveDefault(); ok && p != "" && m != "" {
				return ModelSelection{Provider: p, Model: m, ReasoningEffort: e}
			}
		}
		o := a.Options()
		return ModelSelection{Provider: o.Provider, Model: o.Model, ReasoningEffort: o.ReasoningEffort}
	}}
}

// SetFallback replaces the unset-state function. Used by the host layer to
// upgrade a basic ref (the factory-installed one) with a settings-live
// fallback after agents.Create succeeds — without detaching/re-attaching
// the agent/request waterfall listener. Picks an explicit value still wins
// over the new fallback (dsh selection.current:1 — explicit pick > live).
func (r *ModelSelectionRef) SetFallback(f func() ModelSelection) {
	r.mu.Lock()
	r.fallback = f
	r.mu.Unlock()
}

// Current returns the active selection: the explicit pick when set, else the
// fallback (last request/header → creation options).
func (r *ModelSelectionRef) Current() ModelSelection {
	r.mu.Lock()
	picked, fallback := r.picked, r.fallback
	r.mu.Unlock()
	if picked != nil {
		return *picked
	}
	if fallback != nil {
		return fallback()
	}
	return ModelSelection{}
}

// Set records the selection applied to every following step until replaced.
func (r *ModelSelectionRef) Set(sel ModelSelection) {
	r.mu.Lock()
	r.picked = &sel
	r.mu.Unlock()
}

// Reset discards an explicit selection so the live fallback applies.
func (r *ModelSelectionRef) Reset() {
	r.mu.Lock()
	r.picked = nil
	r.mu.Unlock()
}

// InstallModelSelection installs an Agent-scoped agent/request listener that
// rewrites the routed provider/model/effort to ref.Current() after the
// waterfall's own middleware runs (dsh installModelSelection request half).
// The returned disposer removes the listener; it is also released with the
// agent's scope.
//
// `owner` is captured so the listener only mutates the request whose
// req.Agent matches this very agent. Without that gate, every agent's
// listener fires for every other agent's runStep — they all share the
// tree-wide typedEvent — and the last one to fire overrides req.Options,
// which silently rewrites Session A's request to Session B's selection when
// both are alive. The closure compares by ID so a stale equal-pointer on a
// recycled Agent doesn't poison a follow-up step (dsh selection.current
// invariant: pick wins over the live-default fallback, and per-session state
// must stay per-session).
func InstallModelSelection(agentCtx *cordis.Context, owner Agent, ref *ModelSelectionRef) (func(), error) {
	ownerID := ""
	if owner != nil {
		ownerID = owner.ID()
	}
	return cordis.OnWaterfall(agentCtx, RequestEvent, func(req *RequestPayload, next func() (any, error)) (any, error) {
		res, err := next()
		if err != nil {
			return res, err
		}
		// Per-agent gate: skip mutations for requests that belong to a
		// different agent. All InstallModelSelection listeners register on
		// the tree-wide "agent/request" event, so without filtering every
		// live agent's listener fires on every runStep and the LAST one
		// wins — overriding the request's actual selection with whichever
		// agent happens to register last.
		if req.Agent == nil || req.Agent.ID() != ownerID {
			return res, nil
		}
		sel := ref.Current()
		if sel.Provider != "" && req.Options != nil {
			req.Options.Provider = sel.Provider
			req.Options.Model = sel.Model
			req.Options.ReasoningEffort = sel.ReasoningEffort
		}
		return res, nil
	})
}

// FoldLastRequestConfig recovers the provider/model/effort of a session's most
// recent request/header event. It reads both the nested
// `header.config` shape and the legacy flat shape. ok is false when the log
// carries no request/header.
func FoldLastRequestConfig(sess *session.Session) (provider, model, effort string, ok bool) {
	if sess == nil {
		return "", "", "", false
	}
	events := sess.Events()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "request/header" {
			continue
		}
		raw, err := losslessjson.Marshal(events[i].Data)
		if err != nil {
			return "", "", "", false
		}
		var hdr struct {
			Provider        string `json:"provider"`
			Model           string `json:"model"`
			ReasoningEffort string `json:"reasoningEffort"`
			Header          struct {
				Config struct {
					Provider        string `json:"provider"`
					Model           string `json:"model"`
					ReasoningEffort string `json:"reasoningEffort"`
				} `json:"config"`
			} `json:"header"`
		}
		if json.Unmarshal(raw, &hdr) != nil {
			return "", "", "", false
		}
		provider, model, effort = hdr.Provider, hdr.Model, hdr.ReasoningEffort
		if hdr.Header.Config.Provider != "" {
			provider = hdr.Header.Config.Provider
			model = hdr.Header.Config.Model
			effort = hdr.Header.Config.ReasoningEffort
		}
		return provider, model, effort, provider != ""
	}
	return "", "", "", false
}
