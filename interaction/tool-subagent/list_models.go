package toolsubagent

// list_subagent_models (dsh tool-subagent list-models.ts): model-facing
// discovery of the LLM routes a Session may pick for its children. dsh
// registers it in each Session whose route policy is on; Go registers one
// definition narrowed to those agents (ToolDefinition.VisibleTo), and the
// subagent tool shows its route fields to the same agents (SchemaFor).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gocordis/cordis"

	subagentmodelselection "go-harness/core/subagent-model-selection"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// ListSubagentModelsTool is the dsh tool name.
const ListSubagentModelsTool = "list_subagent_models"

// agentSelectionPolicy is the route policy of the agent's Session, or nil
// when model selection is off for it (dsh selectForSession).
func agentSelectionPolicy(ctx *cordis.Context, agentID string) *subagentmodelselection.ModelSelectionPolicy {
	a, ok := registryGetAgent(ctx, agentID)
	if !ok || a == nil {
		return nil
	}
	return resolveSessionSelectionPolicy(ctx, a)
}

// routeSelectionSchema is the subagent tool as a Session with model
// selection sees it: dsh choiceDescription appended to the description and
// the provider / model / reasoning_effort fields added to the parameters.
func routeSelectionSchema(description string, parameters map[string]any, inheritsParentContext bool) *llm.ToolSchema {
	params, _ := mustValue(parameters).(map[string]any) // deep copy
	props, _ := params["properties"].(map[string]any)
	props["provider"] = map[string]any{
		"type":        "string",
		"description": "LLM provider route for the child. Supply together with model; omit both to use configured child defaults or inherit the parent route.",
	}
	props["model"] = map[string]any{
		"type":        "string",
		"description": "Model id interpreted by provider. Supply together with provider; omit both to use configured child defaults or inherit the parent route.",
	}
	props["reasoning_effort"] = map[string]any{
		"type":        "string",
		"description": "Adapter-owned reasoning effort for the effective child route. Omit to inherit a compatible configured/parent effort or use a newly selected model's default.",
	}
	choice := " Child LLM selection is optional. Omit `provider`, `model`, and `reasoning_effort` to use configured child defaults and inherit compatible missing values from the parent Agent. Supply `provider` and `model` together after using `list_subagent_models` to inspect advertised routes and efforts. Changing the effective route without naming an effort uses the selected model's default effort."
	if inheritsParentContext {
		choice += " Changing the route can prevent provider-side reuse of the inherited conversation prefix."
	}
	return &llm.ToolSchema{Description: description + choice, Parameters: params}
}

// registerListSubagentModels registers the discovery tool once; a second
// model-selection delegation tool shares the first registration.
func registerListSubagentModels(ctx *cordis.Context, rt *tools.ToolRuntime) (func(), error) {
	if _, exists := rt.Get(ListSubagentModelsTool); exists {
		return func() {}, nil
	}
	return rt.Register(&tools.ToolDefinition{
		Name: ListSubagentModelsTool,
		Description: "Discover LLM routes for subagents without changing the current Agent. Call with no arguments to list " +
			"registered providers, with `provider` to list its advertised models, or with `provider` and `model` " +
			"to inspect that exact model and its reasoning efforts. Catalog membership is advisory: an adapter may " +
			"accept an unlisted model id. Use the returned ids with a delegation tool's `provider`, `model`, and " +
			"`reasoning_effort` fields.",
		Parameters: mustValue(map[string]any{
			"type": "object",
			"properties": map[string]any{
				"provider": map[string]any{"type": "string", "description": "Registered LLM provider id. Omit to list providers."},
				"model":    map[string]any{"type": "string", "description": "Exact model id to inspect. Requires provider; omit to list that provider's advertised models."},
			},
		}),
		VisibleTo: func(agentID string) bool { return agentSelectionPolicy(ctx, agentID) != nil },
		Execute: func(signal context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			policy := agentSelectionPolicy(ctx, rc.AgentID)
			if policy == nil {
				return nil, errors.New("subagent model selection is not enabled for this Session")
			}
			rec, _ := args.(map[string]any)
			provider, hasProvider := rec["provider"].(string)
			model, hasModel := rec["model"].(string)
			llmrt, ok := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
			if !ok {
				return nil, errors.New("cannot discover child LLM routes because the `llm` service is unavailable")
			}
			return listSubagentModels(signal, llmrt, policy, provider, hasProvider, model, hasModel)
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			text, _ := value.(string)
			return []llm.ContentBlock{llm.NewTextBlock(text)}, nil
		},
	})
}

// listSubagentModels answers one call (dsh listSubagentModels): the allowed
// providers, one provider's allowed models, or one exact model with its
// reasoning efforts.
func listSubagentModels(
	signal context.Context,
	llmrt *llm.LlmRuntime,
	policy *subagentmodelselection.ModelSelectionPolicy,
	provider string, hasProvider bool,
	model string, hasModel bool,
) (string, error) {
	if hasModel && !hasProvider {
		return "", errors.New("`model` requires `provider`")
	}
	allowsProvider := func(id string) bool {
		for _, r := range policy.Routes {
			if r.Provider == id {
				return true
			}
		}
		return false
	}
	if !hasProvider {
		var lines []string
		for _, p := range llmrt.ListProviders() {
			if allowsProvider(p.ID) {
				lines = append(lines, p.ID+" — "+p.Name)
			}
		}
		if len(lines) == 0 {
			return "(no LLM providers)", nil
		}
		return strings.Join(lines, "\n"), nil
	}
	if provider == "" {
		return "", errors.New("`provider` must be non-empty")
	}
	if !allowsProvider(provider) {
		return "", fmt.Errorf("LLM provider %q is not allowed for this Session", provider)
	}
	registered := false
	var available []string
	for _, p := range llmrt.ListProviders() {
		if p.ID == provider {
			registered = true
		}
		if allowsProvider(p.ID) {
			available = append(available, p.ID)
		}
	}
	if !registered {
		list := strings.Join(available, ", ")
		if list == "" {
			list = "(none)"
		}
		return "", fmt.Errorf("LLM provider %q is not registered; available providers: %s", provider, list)
	}
	if !hasModel {
		models, err := llmrt.ListModels(signal, provider)
		if err != nil {
			return "", err
		}
		var lines []string
		for _, m := range models {
			if policy.IsAllowed(provider, m.ID) {
				lines = append(lines, modelLine(provider, m))
			}
		}
		if len(lines) == 0 {
			return fmt.Sprintf("(no advertised models for %s)", provider), nil
		}
		return strings.Join(lines, "\n"), nil
	}
	if model == "" {
		return "", errors.New("`model` must be non-empty")
	}
	if !policy.IsAllowed(provider, model) {
		return "", fmt.Errorf("child LLM route \"%s/%s\" is not allowed for this Session", provider, model)
	}
	info, err := llmrt.ResolveModelInfo(signal, provider, model)
	if err != nil {
		return "", err
	}
	var efforts []string
	if info.Reasoning != nil {
		for _, e := range info.Reasoning.Efforts {
			line := e.ID
			if e.ID == info.Reasoning.DefaultEffort {
				line += " (default)"
			}
			line += " — " + e.Name
			if e.Description != "" {
				line += ": " + e.Description
			}
			efforts = append(efforts, line)
		}
	}
	effortText := strings.Join(efforts, "\n")
	if effortText == "" {
		effortText = "(no advertised reasoning efforts)"
	}
	return modelLine(provider, info.ModelInfo) + "\nReasoning efforts:\n" + effortText, nil
}

// modelLine renders one advertised or resolved model (dsh modelLine).
func modelLine(provider string, m llm.ModelInfo) string {
	line := fmt.Sprintf("%s/%s — %s", provider, m.ID, m.Name)
	if m.Description != "" {
		line += ": " + m.Description
	}
	return line
}
