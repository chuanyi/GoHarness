// Pure algorithmic primitives for subagent model selection (dsh
// @deepseek-ai/dsh-tool-subagent/src/model-selection.ts).
//
// All functions here are deterministic and side-effect-free. The settings
// service (settings.go) and the projection unit (state.go) call into
// them; tool-subagent's execute path (Phase B) will too.

package subagentmodelselection

import (
	"errors"
	"fmt"
	"strings"
)

// SettingsNamespace is the settings section this package owns
// (dsh SUBAGENT_MODEL_SELECTION_SETTINGS_NAMESPACE).
const SettingsNamespace = "subagent-model-selection-settings"

// formerSettingsNamespace is the name the section was stored under before
// dsh 0.1.7 keyed settings by profile entry id (the plugin is
// subagent-model-selection-settings); installSection imports it once.
const formerSettingsNamespace = "subagent-model-selection"

// SessionEventType is the session event recorded once before the policy
// reaches a model request (dsh 'subagent/model-selection-policy').
const SessionEventType = "subagent/model-selection-policy"

// ProjectionKey is the session projection key written by the projection
// unit registered by state.go (dsh subagentModelSelectionPolicy).
const ProjectionKey = "subagentModelSelectionPolicy"

// AllowedModelRoute is one exact child LLM route authorized by a user
// setting (dsh AllowedModelRoute).
type AllowedModelRoute struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// String renders one route as "provider/model" — matches the
// dsh-side quoted error format.
func (r AllowedModelRoute) String() string {
	return r.Provider + "/" + r.Model
}

// Key returns a stable identity for one route (NUL separator avoids the
// provider "/ model" collision; dsh modelRouteKey).
func (r AllowedModelRoute) Key() string {
	return r.Provider + "\x00" + r.Model
}

// ModelSelectionPolicy is the route-selection authority captured for one
// delegation definition (dsh ModelSelectionPolicy).
type ModelSelectionPolicy struct {
	Routes []AllowedModelRoute
}

// IsAllowed reports whether one (provider, model) pair matches the policy.
// Empty fields are rejected: a route without both halves is malformed.
func (p *ModelSelectionPolicy) IsAllowed(provider, model string) bool {
	if provider == "" || model == "" {
		return false
	}
	for _, r := range p.Routes {
		if r.Provider == provider && r.Model == model {
			return true
		}
	}
	return false
}

// ValidateAllowedModelRoutes rejects empty fields and duplicates. Pure
// inheritance remains outside the policy because no model-facing choice
// occurred; any explicit route or effort field must resolve to an allowed
// route (dsh assertAllowedModelRoutes).
func ValidateAllowedModelRoutes(routes []AllowedModelRoute) error {
	seen := map[string]bool{}
	for i, r := range routes {
		if r.Provider == "" || r.Model == "" {
			return fmt.Errorf(
				"subagent model selection requires non-empty provider and model ids (entry %d)",
				i,
			)
		}
		key := r.Key()
		if seen[key] {
			return fmt.Errorf(
				"subagent model selection repeats route %q",
				r.String(),
			)
		}
		seen[key] = true
	}
	return nil
}

// DelegationModelRequest is the model-facing child LLM route fields
// carried by a tool call (dsh DelegationModelRequest).
//
// All three are optional; presence is tested by HasDelegationModelRequest.
// Empty strings are equivalent to absent.
type DelegationModelRequest struct {
	Provider        string
	Model           string
	ReasoningEffort string
}

// HasDelegationModelRequest reports whether at least one route or effort
// field is present (dsh hasDelegationModelRequest).
func HasDelegationModelRequest(r DelegationModelRequest) bool {
	return r.Provider != "" || r.Model != "" || r.ReasoningEffort != ""
}

// AgentOptionsResolved is the resolved child agent options carried through
// the merge. Modeled after dsh AgentOptions; the go-harness
// subagent.AgentOptionsOverrides seam is a subset (no ReasoningEffort
// yet) — Phase B will widen it.
type AgentOptionsResolved struct {
	Provider        string
	Model           string
	ReasoningEffort string
}

// IsZero reports whether the resolved options carry no route or effort
// values — the parent-only inheritance case.
func (o *AgentOptionsResolved) IsZero() bool {
	return o == nil || (o.Provider == "" && o.Model == "" && o.ReasoningEffort == "")
}

// RequestedAgentOptions merges model-supplied selection fields over
// configured child defaults. Provider and model form one route and must be
// supplied together. Changing that route without an effort clears the
// configured route-owned effort.
//
// Returns the configured value unchanged when the request carries no
// fields (caller inherits whatever was already resolved).
func RequestedAgentOptions(
	parent, configured *AgentOptionsResolved,
	request DelegationModelRequest,
	enabled bool,
) (*AgentOptionsResolved, error) {
	if !HasDelegationModelRequest(request) {
		return configured, nil
	}
	if !enabled {
		return nil, errors.New("child model selection is disabled for this tool instance")
	}
	if (request.Provider == "") != (request.Model == "") {
		return nil, errors.New("child LLM `provider` and `model` must be supplied together")
	}
	if request.Provider == "" || request.Model == "" {
		return nil, errors.New("child LLM `provider` and `model` must be non-empty")
	}
	if request.ReasoningEffort == "" { //nolint:staticcheck // SA9003
		// Distinguish "omitted" from "empty string" is moot here because
		// HasDelegationModelRequest treats "" as absent.
	}

	baseline := configured
	if baseline == nil {
		baseline = parent
	}
	var baselineProvider, baselineModel, baselineEffort string
	if baseline != nil {
		baselineProvider = baseline.Provider
		baselineModel = baseline.Model
		baselineEffort = baseline.ReasoningEffort
	}
	routeChanged := request.Provider != baselineProvider || request.Model != baselineModel

	out := &AgentOptionsResolved{}
	if configured != nil {
		*out = *configured
	}
	if routeChanged && request.ReasoningEffort == "" {
		// Clear the configured route-owned effort: the new route must
		// resolve its own default rather than inheriting the prior one.
		out.ReasoningEffort = ""
	}
	out.Provider = request.Provider
	out.Model = request.Model
	if request.ReasoningEffort != "" {
		out.ReasoningEffort = request.ReasoningEffort
	}
	_ = baselineEffort
	return out, nil
}

// AssertAllowedModelSelection enforces a settings-owned route list at the
// operation that creates the child. A nil policy means model selection is
// disabled — pure inheritance is the only path.
//
// The check is skipped when the request carries no fields (pure inheritance
// passes through); an explicit route or effort must resolve to an allowed
// route.
func AssertAllowedModelSelection(
	policy *ModelSelectionPolicy,
	parent, requested *AgentOptionsResolved,
	request DelegationModelRequest,
) error {
	if policy == nil || !HasDelegationModelRequest(request) {
		return nil
	}
	provider, model := "", ""
	if requested != nil {
		provider, model = requested.Provider, requested.Model
	}
	if provider == "" && model == "" && parent != nil {
		provider, model = parent.Provider, parent.Model
	}
	if provider == "" || model == "" {
		return errors.New("cannot select child LLM values without an effective provider and model")
	}
	if policy.IsAllowed(provider, model) {
		return nil
	}
	return fmt.Errorf("child LLM route %q is not allowed for this Session", provider+"/"+model)
}

// HasConfiguredLlmSelection reports whether configured Agent options
// require route validation before delegation (dsh hasConfiguredLlmSelection).
func HasConfiguredLlmSelection(options *AgentOptionsResolved) bool {
	return !options.IsZero()
}

// routeSeparator is the canonical "provider/model" separator used in
// error messages and wire payloads (dsh uses backslash NUL internally;
// rendered error strings use slash).
const routeSeparator = "/"

// splitRoute is a small helper for tests and round-trip debugging —
// "provider/model" → AllowedModelRoute. Whitespace tolerated.
func splitRoute(s string) (AllowedModelRoute, error) {
	idx := strings.Index(s, routeSeparator)
	if idx < 0 {
		return AllowedModelRoute{}, fmt.Errorf("route %q missing %q separator", s, routeSeparator)
	}
	return AllowedModelRoute{
		Provider: strings.TrimSpace(s[:idx]),
		Model:    strings.TrimSpace(s[idx+len(routeSeparator):]),
	}, nil
}
