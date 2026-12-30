// Durable per-Session state for the user-controlled model-selection opt-in
// (dsh @deepseek-ai/dsh-tool-subagent/src/model-selection-state.ts).
//
// The projection unit captures the policy once per Session: agent
// publication appends a `subagent/model-selection-policy` event before
// the first model request; subsequent events are no-ops. tool-subagent's
// Phase B integration will call RecordSubagentModelSelection exactly
// once when the delegation tool definition is composed.

package subagentmodelselection

import (
	"errors"
	"fmt"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// PolicyState is the projection cell: either nil (selection disabled /
// not yet recorded) or a detached list of exact routes the Session
// authorizes (dsh SessionProjectionStateMap.subagentModelSelectionPolicy).
type PolicyState []AllowedModelRoute

// PolicyProjectionDefinition defines the `subagentModelSelectionPolicy`
// fold unit. Session-controller registers it during its
// `registerBuiltinProjections` step — keeping all client-visible units
// in one place avoids the projections-seed stripping earlier key values
// (see session-controller/projections.go header note).
func PolicyProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ProjectionKey,
		StateVersion: 1,
		Init: func(_ session.Header) any {
			// Untyped nil so reference-equality checks against the
			// captured-state zero value behave intuitively (typed-nil
			// slices do NOT compare equal to `any(nil)`).
			return nil
		},
		Apply: func(state any, ev session.Event) any {
			policy, _ := state.(PolicyState)
			if len(policy) > 0 {
				// Already recorded: subsequent events are no-ops, and
				// the same reference suppresses view recomputation.
				return policy
			}
			if ev.Type != SessionEventType {
				// No policy yet and the event is unrelated: keep the
				// no-policy cell shape (untyped nil — typed-nil slices
				// confuse reference-equality gates elsewhere).
				if policy == nil {
					return nil
				}
				return policy
			}
			routes, err := routesFromEvent(ev.Data)
			if err != nil {
				// Don't swallow: the registry forwards the error via
				// the fold error channel and the offending event is
				// rejected before it can poison downstream units.
				panic(fmt.Errorf("subagent-model-selection: %w", err))
			}
			if len(routes) == 0 {
				panic(errors.New(
					"subagent-model-selection: subagent/model-selection-policy requires at least one route",
				))
			}
			// Validate that the recorded routes are themselves a valid
			// route list (mirrors dsh assertAllowedModelRoutes on the
			// event payload).
			if err := ValidateAllowedModelRoutes(routes); err != nil {
				panic(fmt.Errorf("subagent-model-selection: %w", err))
			}
			out := make(PolicyState, len(routes))
			copy(out, routes)
			return out
		},
		View: func(state any) any {
			policy, _ := state.(PolicyState)
			if len(policy) == 0 {
				return nil
			}
			// Detach the slice so view consumers may retain without
			// watching for later edits (dsh doc contract).
			out := make([]AllowedModelRoute, len(policy))
			copy(out, policy)
			return out
		},
	}
}

// routesFromEvent decodes the losslessjson-friendly event payload into a
// typed route slice. The session package stores data as a map[string]any
// for log events other than surface-eligible ones; this helper accepts
// both that shape and a typed slice for direct callers.
func routesFromEvent(data any) ([]AllowedModelRoute, error) {
	if data == nil {
		return nil, errors.New("subagent/model-selection-policy event data is nil")
	}
	switch v := data.(type) {
	case []AllowedModelRoute:
		return v, nil
	case map[string]any:
		arr, ok := v["allowedModels"].([]any)
		if !ok {
			return nil, errors.New("subagent/model-selection-policy: missing allowedModels array")
		}
		out := make([]AllowedModelRoute, 0, len(arr))
		for i, e := range arr {
			rec, ok := e.(map[string]any)
			if !ok {
				return nil, fmt.Errorf(
					"subagent/model-selection-policy: allowedModels[%d] must be an object",
					i,
				)
			}
			provider, _ := rec["provider"].(string)
			model, _ := rec["model"].(string)
			if provider == "" || model == "" {
				return nil, fmt.Errorf(
					"subagent/model-selection-policy: allowedModels[%d] requires non-empty provider and model",
					i,
				)
			}
			out = append(out, AllowedModelRoute{Provider: provider, Model: model})
		}
		return out, nil
	default:
		return nil, fmt.Errorf("subagent/model-selection-policy: unsupported data shape %T", data)
	}
}

// RecordSubagentModelSelection appends the route policy once, before
// its definition can reach a model request (dsh
// recordSubagentModelSelection). The Session ignores duplicate calls:
// once a policy is recorded it survives every later read.
func RecordSubagentModelSelection(sess *session.Session, routes []AllowedModelRoute) error {
	if sess == nil {
		return errors.New("subagent-model-selection: nil session")
	}
	if err := ValidateAllowedModelRoutes(routes); err != nil {
		return err
	}
	if len(routes) == 0 {
		return errors.New(
			"subagent-model-selection: subagent/model-selection-policy requires at least one route",
		)
	}
	detached := make([]AllowedModelRoute, len(routes))
	copy(detached, routes)
	payload := map[string]any{
		"allowedModels": routesToAny(detached),
	}
	sess.Append(SessionEventType, payload)
	return nil
}

// routesToAny renders a typed route slice as []any of map entries —
// the losslessjson-friendly shape session.Append accepts.
func routesToAny(routes []AllowedModelRoute) []any {
	out := make([]any, 0, len(routes))
	for _, r := range routes {
		out = append(out, map[string]any{"provider": r.Provider, "model": r.Model})
	}
	return out
}

// PolicyFromSnapshot reads one captured policy out of a projection
// snapshot, returning nil when the unit is absent or the cell is empty.
// tool-subagent (Phase B) calls this on the parent agent's projection
// snapshot to find an inherited policy before applying one-shot
// inheritance from the live settings namespace.
func PolicyFromSnapshot(snap sessionproj.ProjectionSnapshot) *ModelSelectionPolicy {
	raw, ok := snap.Values[ProjectionKey]
	if !ok || raw == nil {
		return nil
	}
	// Snapshot values are View output ([]AllowedModelRoute); accept the
	// fold state type too. Asserting only PolicyState never matched a
	// real snapshot, so a captured policy was never read back: every
	// lookup re-sampled the live setting and appended another capture
	// event.
	var policy []AllowedModelRoute
	switch v := raw.(type) {
	case []AllowedModelRoute:
		policy = v
	case PolicyState:
		policy = v
	}
	if len(policy) == 0 {
		return nil
	}
	routes := make([]AllowedModelRoute, len(policy))
	copy(routes, policy)
	return &ModelSelectionPolicy{Routes: routes}
}
