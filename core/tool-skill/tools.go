package toolskill

// The model-facing `skill` tool — dsh parity (packages/skill/tool-skill/
// src/index.ts:81-161):
//
//   - schema: {name:string, required} (kebab-case validated by the
//     registry's get())
//   - execute: session catalog lookup → modelInvocable guard → returns
//     {name, provider, description, content}
//   - render: wraps the value as <skill_content name="…">…</skill_content>
//     so the model sees the same XML it sees from a `/name` slash
//     injection
//
// The runtime owns the per-call execution; this file owns the surface
// (description, parameters, execute, render) and the Register hook that
// binds it to a ToolRuntime + ctx.Effect disposer.

import (
	"context"
	"fmt"

	"gocordis/cordis"

	"go-harness/core/skill"
	skillfilesystem "go-harness/core/skill-filesystem"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// toolName is the wire / model-visible name (dsh: 'skill').
const toolName = "skill"

// toolDescription mirrors dsh tool-skill describe(): one short line that
// nudges the model to use it when the catalog preview is not enough.
const toolDescription = "Load the full instructions of a skill into context. " +
	"Use it when a skill's description in the available skills catalog matches the current task. " +
	"Returns the skill body so the rest of the conversation can follow it."

// parametersSchema is the JSON Schema for the `skill` tool input.
var parametersSchema = losslessjson.MustUnmarshal([]byte(`{
  "type": "object",
  "properties": {
    "name": {
      "type": "string",
      "description": "The kebab-case name of the skill to load."
    }
  },
  "required": ["name"],
  "additionalProperties": false
}`))

// Register installs the `skill` tool on rt, bound to ctx's fiber.
func Register(ctx *cordis.Context, rt *tools.ToolRuntime, reg *skill.Registry) error {
	def := &tools.ToolDefinition{
		Name:            toolName,
		Description:     toolDescription,
		Parameters:      parametersSchema,
		ConcurrencySafe: true,
		Execute:         makeExecutor(reg),
		Render:          renderResult,
	}
	dispose, err := rt.Register(def)
	if err != nil {
		return err
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			dispose()
			return nil
		}, nil
	})
}

// makeExecutor returns the tool body. The registry lookup is the only
// nontrivial piece: it surfaces skill-not-found as a tool-error result
// (IsError=true after the runtime's normalization) and the
// modelInvocable guard as a structured code so callers can branch.
// resourceBase travels alongside content so the model can read the
// skill's auxiliary files (scripts/, references/) via fs tools.
func makeExecutor(reg *skill.Registry) func(context.Context, losslessjson.Value, tools.RunContext) (losslessjson.Value, error) {
	return func(_ context.Context, args losslessjson.Value, run tools.RunContext) (losslessjson.Value, error) {
		m, ok := args.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("skill: arguments must be an object")
		}
		name, _ := m["name"].(string)
		if name == "" {
			return nil, fmt.Errorf("skill: name is required")
		}
		var cwd string
		if run.Session != nil {
			cwd = run.Session.Header().Cwd
		}
		def, err := skillfilesystem.SessionCatalog(reg, cwd).Get(name)
		if err != nil {
			return map[string]any{
				"code":    "skill-not-found",
				"message": err.Error(),
			}, nil
		}
		if !def.Invocation.ModelInvocable {
			return map[string]any{
				"code":    "skill-not-model-invocable",
				"message": fmt.Sprintf("skill %q is not invokable by the model", name),
			}, nil
		}
		return map[string]any{
			"name":         def.Name,
			"provider":     def.Provider,
			"description":  def.Description,
			"content":      def.Content,
			"resourceBase": def.ResourceBase,
		}, nil
	}
}

// renderResult turns one tool value into the model-facing content
// blocks. Errors render as a single text block naming the code; success
// renders as <skill_content name="…">…</skill_content> so the model's
// downstream parsing is symmetric with the slash injection path.
func renderResult(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
	_ = args
	m, _ := value.(map[string]any)
	if code, ok := m["code"].(string); ok {
		msg, _ := m["message"].(string)
		return []llm.ContentBlock{{
			Type: "text",
			Text: fmt.Sprintf("skill tool error (%s): %s", code, msg),
		}}, nil
	}
	name, _ := m["name"].(string)
	content, _ := m["content"].(string)
	return []llm.ContentBlock{{
		Type: "text",
		Text: fmt.Sprintf("<skill_content name=%q>\n%s\n</skill_content>", name, content),
	}}, nil
}
