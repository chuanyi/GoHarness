// Package toolaskuser is the Go port of @deepseek-ai/dsh-tool-ask-user:
// the model-facing `ask_user_question` tool. The tool pauses the agent
// turn until a UI answerer settles the question, then returns the answer
// as the tool's canonical value.
//
// Wire shape mirrors dsh
// `packages/interaction/tool-ask-user/src/index.ts`:
//   - parameters: `{questions: [{id, question, header?, options?, multi_select?, detail?}, ...]}`
//   - canonical value: `{answers: [{id, selected, custom?}, ...]}`
//   - render: JSON.stringify(value) → one text block
//
// The tool consumes `ctx.userQuestions.Ask(...)` (already wired by
// core/user-questions + the user-questions-controller); this file only
// adapts the model-facing surface — the wire bridge and the browser-side
// composer are unchanged from M0.
package toolaskuser

import (
	"context"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/tools"
	"go-harness/core/user-questions"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// PluginName is the cordis plugin name (mirrors loader.Register key in
// cordis.yml's `name: tool-ask-user` entry).
const PluginName = "tool-ask-user"

// askUserQuestionDescription mirrors dsh `tool-ask-user/src/index.ts:16-17`.
const askUserQuestionDescription = "Ask the user a concise question when you need confirmation, a choice, or missing information before proceeding. " +
	"Send one or more questions, each with a stable id that will be echoed in the answer."

// askUserQuestionParams mirrors dsh `tool-ask-user/src/index.ts:23-57`.
// `additionalProperties: true` on nested objects matches the dsh wire:
// the model may emit `description` / `preview` etc. on options or items
// without breaking the validator. The Go-side parser only reads the
// fields it cares about; the rest passes through into
// user-questions.AskUserQuestionItem.
func askUserQuestionParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{
			"questions":{
				"type":"array",
				"items":{
					"type":"object",
					"additionalProperties":true,
					"properties":{
						"id":          {"type":"string"},
						"question":    {"type":"string"},
						"header":      {"type":"string"},
						"detail":      {"type":"string"},
						"options":{
							"type":"array",
							"items":{
								"type":"object",
								"additionalProperties":true,
								"properties":{
									"label":       {"type":"string"},
									"description": {"type":"string"}
								}
							}
						},
						"multi_select":{"type":"boolean"}
					},
					"required":["id","question"]
				}
			}
		},
		"required":["questions"]
	}`))
}

func init() { loader.Register(PluginName, Plugin()) }

// Plugin wires the ask_user_question tool into the tools runtime. The
// Inject list pulls in `tools` (gate) + `userQuestions` (the seam the
// tool blocks on); the runtime call surface `t.Execute` then defers to
// Service.Ask. No agent registry dependency — the tool only needs the
// RunContext-supplied AgentID, which the seam uses to scope the
// waterfall to the calling session.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools", "userQuestions"},
		Apply: func(ctx *cordis.Context, _ any) error {
			toolrt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("%s: tools runtime missing", PluginName)
			}
			uq, _ := cordis.GetAs[*userquestions.Service](ctx, userquestions.ServiceName)
			if uq == nil {
				return fmt.Errorf("%s: userQuestions service missing", PluginName)
			}
			_, err := toolrt.Register(&tools.ToolDefinition{
				Name:        "ask_user_question",
				Description: askUserQuestionDescription,
				Parameters:  askUserQuestionParams(),
				Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					return executeAsk(uq, args, rc)
				},
				Render: renderAskResult,
			})
			return err
		},
	}
}

// executeAsk mirrors dsh `tool-ask-user/src/index.ts:80-99`:
//  1. validate questions array shape
//  2. map each item (snake_case → camelCase; options.label/description)
//  3. call userQuestions.Ask() with RunContext.AgentID + Signal
//  4. map the answer back (camelCase → snake_case; pass custom only when
//     non-empty so the model-facing result never carries `custom: ""`)
func executeAsk(uq *userquestions.Service, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	rec, _ := args.(map[string]any)
	rawQuestions, _ := rec["questions"].([]any)
	if len(rawQuestions) == 0 {
		return nil, fmt.Errorf("ask_user_question requires at least one question")
	}
	items := make([]userquestions.AskUserQuestionItem, 0, len(rawQuestions))
	for i, raw := range rawQuestions {
		item, err := mapQuestionItem(i, raw)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	answer, err := uq.Ask(userquestions.AskUserQuestionRequest{
		Questions: items,
		AgentID:   rc.AgentID,
		Signal:    rc.Signal,
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	answers := make([]map[string]any, 0, len(answer.Answers))
	for _, a := range answer.Answers {
		entry := map[string]any{
			"id":       a.ID,
			"selected": append([]string(nil), a.Selected...),
		}
		if a.Custom != "" {
			entry["custom"] = a.Custom
		}
		answers = append(answers, entry)
	}
	out["answers"] = answers
	return out, nil
}

// mapQuestionItem parses one model-facing question into the seam's
// AskUserQuestionItem. Only `id` and `question` are required; the rest
// is opt-in. We intentionally do NOT validate the intent kind here —
// ask_user_question is a generic question flow; only exit_plan_mode
// builds the plan-review intent (interaction/exit-plan-mode/plugin.go
// constructs it directly).
func mapQuestionItem(idx int, raw any) (userquestions.AskUserQuestionItem, error) {
	rec, ok := raw.(map[string]any)
	if !ok {
		return userquestions.AskUserQuestionItem{}, fmt.Errorf("questions[%d] must be an object", idx)
	}
	id, _ := losslessjson.String(rec["id"])
	question, _ := losslessjson.String(rec["question"])
	if id == "" || question == "" {
		return userquestions.AskUserQuestionItem{}, fmt.Errorf("questions[%d] requires non-empty id and question", idx)
	}
	item := userquestions.AskUserQuestionItem{
		ID:       id,
		Question: question,
	}
	if h, ok := losslessjson.String(rec["header"]); ok && h != "" {
		item.Header = h
	}
	if d, ok := losslessjson.String(rec["detail"]); ok && d != "" {
		item.Detail = d
	}
	if ms, ok := asBool(rec["multi_select"]); ok {
		item.MultiSelect = ms
	}
	if opts, ok := rec["options"].([]any); ok && len(opts) > 0 {
		item.Options = make([]userquestions.AskUserQuestionOption, 0, len(opts))
		for j, rawOpt := range opts {
			orec, ok := rawOpt.(map[string]any)
			if !ok {
				return userquestions.AskUserQuestionItem{}, fmt.Errorf("questions[%d].options[%d] must be an object", idx, j)
			}
			label, _ := losslessjson.String(orec["label"])
			if label == "" {
				return userquestions.AskUserQuestionItem{}, fmt.Errorf("questions[%d].options[%d] requires non-empty label", idx, j)
			}
			opt := userquestions.AskUserQuestionOption{Label: label}
			if d, ok := losslessjson.String(orec["description"]); ok && d != "" {
				opt.Description = d
			}
			item.Options = append(item.Options, opt)
		}
	}
	return item, nil
}

// asBool reads a JSON boolean field, accepting both plain bool and the
// losslessjson-shaped values (json.Number is rare here but handled for
// symmetry with other field readers).
func asBool(v any) (bool, bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	}
	return false, false
}

// renderAskResult is the dsh `output.render` equivalent: marshal the
// canonical AskUserQuestionAnswer value as a single text block. Models
// that ask the value directly see structured JSON; the JSON envelope
// matches dsh wire shape so any downstream parser (subagent projection
// fold, AskQuestionRow card) gets the same field names.
func renderAskResult(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
	raw, err := losslessjson.Marshal(value)
	if err != nil {
		return nil, err
	}
	return []llm.ContentBlock{llm.NewTextBlock(string(raw))}, nil
}
