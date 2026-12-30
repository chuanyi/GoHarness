// Durable per-Session model-selection projection (dsh
// model-selection-projection.ts).
//
// The unit folds the session log to expose {lastUsed, next} to the
// browser ModelDirectory.syncInputs (web-frontend/packages/client/
// ui-model-selection/src/client/directory.ts). Without this unit the
// faceOf('modelSelection') snapshot stays `undefined` and the front
// end pins the menu at "正在刷新模型列表…" even though the catalog
// itself is ready — see docs/diagnostics/2026-09-model-loading.md.
//
// Folding sources:
//   - request/header events: a request that actually routed carries
//     `data.header.config.{provider, model, reasoningEffort}`. Each new
//     header adopts as lastUsed (the durable fact for resume / cold
//     list summaries).
//   - model/selection events: an explicit pick the user just made in the
//     UI (dsh selectModel flow). Carries {provider, model, reasoningEffort}.
//     Adopt as pending — pending wins over lastUsed in the view because
//     the user wants the next prompt to use the new pick.
//
// Initial state for a fresh Session: {lastUsed: nil, pending: nil}.
// View: {lastUsed: state.lastUsed, next: state.pending ?? state.lastUsed}.
//
// The override field shows whether the route was explicitly selected.

package agent

import (
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// ModelSelectionProjectionKey is the wire key for the modelSelection
// projection cell (dsh AGENT_DEFAULT_MODEL_SETTINGS_NAMESPACE's
// projection twin — note the namespace is the settings storage key,
// the projection key is its own client-visible name).
const ModelSelectionProjectionKey = "modelSelection"

// SelectionRecord is one row of the modelSelection fold state — the
// wire shape (`lastUsed` / `next` plus an optional reasoningEffort).
type SelectionRecord struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

// modelSelectionState is the fold unit's state. Both pointers are
// untyped nil when absent — using typed-nil SelectionRecord pointers
// here would defeat the reference-equality gate on stable states
// (typed nil ≠ untyped nil at the interface level).
type modelSelectionState struct {
	lastUsed *SelectionRecord
	pending  *SelectionRecord
}

// ModelSelectionProjectionDefinition defines the `modelSelection` fold
// unit. session-controller.registerBuiltinProjections installs it so
// every follow-opening baseline carries the modelSelection cell —
// otherwise the client's projection-store seed would strip any
// previously-served cell on the next session event (the seed-delete
// semantics documented at session-controller/projections.go:6-10).
func ModelSelectionProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ModelSelectionProjectionKey,
		StateVersion: 3,
		Init: func(_ session.Header) any {
			return modelSelectionState{}
		},
		Apply: func(state any, ev session.Event) any {
			s, _ := state.(modelSelectionState)
			switch ev.Type {
			case "model/selection":
				if selectionInheritsDefault(ev.Data) {
					return modelSelectionState{lastUsed: s.lastUsed}
				}
				sel := selectionFromModelSelectionEvent(ev.Data)
				if sel == nil {
					return s
				}
				if s.pending != nil && s.pending.Provider == sel.Provider && s.pending.Model == sel.Model && s.pending.ReasoningEffort == sel.ReasoningEffort {
					return s // same reference; stable
				}
				return modelSelectionState{lastUsed: s.lastUsed, pending: sel}
			case "request/header":
				sel := selectionFromRequestHeaderEvent(ev.Data)
				if sel == nil {
					return s
				}
				if s.lastUsed != nil && s.lastUsed.Provider == sel.Provider && s.lastUsed.Model == sel.Model && s.lastUsed.ReasoningEffort == sel.ReasoningEffort && s.pending == nil {
					return s // no-op: lastUsed unchanged, no pending
				}
				return modelSelectionState{lastUsed: sel, pending: s.pending}
			default:
				return s
			}
		},
		View: func(state any) any {
			s, _ := state.(modelSelectionState)
			// Box typed-nil pointers through a real nil interface value so
			// the JSON wire emits `null` instead of `{}` and consumers can
			// distinguish "absent" from "empty record". A typed nil
			// `*SelectionRecord` printed directly serializes to `null`
			// but reads back as a typed nil that ≠ the untyped nil the
			// zod schema compares against — the box trick keeps the Go
			// view and the wire value aligned.
			lastUsed := boxedSelection(s.lastUsed)
			next := boxedSelection(s.lastUsed)
			if s.pending != nil {
				next = boxedSelection(s.pending)
			}
			return map[string]any{
				"lastUsed": lastUsed,
				"next":     next,
				"override": boxedSelection(s.pending),
			}
		},
	}
}

// ModelSelectionOverride reads the last explicit route in a saved session.
func ModelSelectionOverride(sess *session.Session) *SelectionRecord {
	events := sess.Events()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "model/selection" {
			if selectionInheritsDefault(events[i].Data) {
				return nil
			}
			if sel := selectionFromModelSelectionEvent(events[i].Data); sel != nil {
				return sel
			}
		}
	}
	return nil
}

func selectionInheritsDefault(data any) bool {
	rec, _ := data.(map[string]any)
	inherit, _ := rec["inheritDefault"].(bool)
	return inherit
}

// boxedSelection returns nil when the pointer is nil and the concrete
// record otherwise. Two-step because returning a typed-nil pointer
// directly in an `any` would serialize to JSON null but compare unequal
// to a fresh `nil` (typed-nil interface gotcha).
func boxedSelection(p *SelectionRecord) any {
	if p == nil {
		return nil
	}
	return p
}

// selectionFromRequestHeaderEvent reads {header.config.{provider,
// model, reasoningEffort}} out of a request/header event. Returns nil
// when the payload is missing or malformed (the registry surfaces fold
// errors through its own channel; we prefer a silent no-op here so a
// bad event doesn't poison the rest of the unit's history).
func selectionFromRequestHeaderEvent(data any) *SelectionRecord {
	if data == nil {
		return nil
	}
	root, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	header, ok := root["header"].(map[string]any)
	if !ok {
		return nil
	}
	config, ok := header["config"].(map[string]any)
	if !ok {
		return nil
	}
	provider, _ := config["provider"].(string)
	model, _ := config["model"].(string)
	if provider == "" || model == "" {
		return nil
	}
	sel := &SelectionRecord{Provider: provider, Model: model}
	if effort, ok := config["reasoningEffort"].(string); ok {
		sel.ReasoningEffort = effort
	}
	return sel
}

// selectionFromModelSelectionEvent reads {provider, model,
// reasoningEffort?} out of a model/selection event. Mirrors the dsh
// event payload exactly so the wire shape is forward-compatible when
// llm-controller.handleSessionSelectModel eventually starts emitting
// the event.
func selectionFromModelSelectionEvent(data any) *SelectionRecord {
	if data == nil {
		return nil
	}
	rec, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	provider, _ := rec["provider"].(string)
	model, _ := rec["model"].(string)
	if provider == "" || model == "" {
		return nil
	}
	sel := &SelectionRecord{Provider: provider, Model: model}
	if effort, ok := rec["reasoningEffort"].(string); ok {
		sel.ReasoningEffort = effort
	}
	return sel
}
