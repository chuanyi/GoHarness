package toolaskuser_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/core/user-questions"
	toolaskuser "go-harness/interaction/tool-ask-user"
	"go-harness/util/losslessjson"
)

// mountRig stands up the minimum cordis context that lets tool-ask-user
// apply: tools runtime + user-questions service. The user-questions
// waterfall listener installed by each test is what settles the ask().
func mountRig(t *testing.T) (*cordis.Context, *tools.ToolRuntime, *userquestions.Service) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "sessions",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", session.NewStore(c), nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount sessions: %v", err)
	}
	if _, err := ctx.Plugin(systemprompt.Plugin(), nil); err != nil {
		t.Fatalf("mount system-prompt: %v", err)
	}
	if _, err := ctx.Plugin(tools.Plugin(), nil); err != nil {
		t.Fatalf("mount tools: %v", err)
	}
	if _, err := ctx.Plugin(userquestions.Plugin(), nil); err != nil {
		t.Fatalf("mount user-questions: %v", err)
	}
	if _, err := ctx.Plugin(toolaskuser.Plugin(), nil); err != nil {
		t.Fatalf("mount tool-ask-user: %v", err)
	}
	toolrt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		t.Fatalf("tools runtime missing")
	}
	uq, ok := cordis.GetAs[*userquestions.Service](ctx, userquestions.ServiceName)
	if !ok {
		t.Fatalf("userQuestions service missing")
	}
	return ctx, toolrt, uq
}

// TestToolRegistered is the registration smoke test: apply() must put
// ask_user_question into the tools runtime. No execution — we only
// confirm the model-facing surface is wired.
func TestToolRegistered(t *testing.T) {
	_, toolrt, _ := mountRig(t)
	def, ok := toolrt.Get("ask_user_question")
	if !ok {
		t.Fatal("ask_user_question not registered")
	}
	if def.Description == "" {
		t.Errorf("description empty")
	}
	if def.Parameters == nil {
		t.Fatalf("parameters schema missing")
	}
	// Spot-check the schema: top-level object with `questions` array.
	rec, ok := def.Parameters.(map[string]any)
	if !ok {
		t.Fatalf("parameters = %T, want object", def.Parameters)
	}
	if rec["type"] != "object" {
		t.Errorf("type = %v, want object", rec["type"])
	}
	props, ok := rec["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties missing or wrong shape")
	}
	q, ok := props["questions"].(map[string]any)
	if !ok {
		t.Fatalf("properties.questions missing or wrong shape")
	}
	if q["type"] != "array" {
		t.Errorf("questions.type = %v, want array", q["type"])
	}
}

// TestExecuteRoutesToUserQuestionsAsk drives a full ask() through the
// tool runtime with an in-process waterfall answerer. The answerer
// echoes the first option of the first question back as the answer; the
// tool's canonical value must be a {answers:[{id,selected}]} shape.
func TestExecuteRoutesToUserQuestionsAsk(t *testing.T) {
	ctx, toolrt, uq := mountRig(t)

	// Install the answerer before Execute so it covers the ask() call.
	dispose, err := cordis.OnWaterfall(ctx, userquestions.RequestEvent,
		func(req *userquestions.AskUserQuestionRequest, next func() (*userquestions.AskUserQuestionAnswer, error)) (*userquestions.AskUserQuestionAnswer, error) {
			if len(req.Questions) != 1 {
				return nil, errors.New("expected exactly 1 question")
			}
			q := req.Questions[0]
			if q.ID != "pick-mode" {
				return nil, errors.New("expected id=pick-mode, got " + q.ID)
			}
			if len(q.Options) < 1 {
				return nil, errors.New("expected at least 1 option")
			}
			// Echo the first option's label back as the chosen answer.
			return &userquestions.AskUserQuestionAnswer{
				Answers: []userquestions.AskUserQuestionAnswerItem{{
					ID:       q.ID,
					Selected: []string{q.Options[0].Label},
				}},
			}, nil
		})
	if err != nil {
		t.Fatalf("subscribe waterfall: %v", err)
	}
	defer dispose()

	args := losslessjson.MustUnmarshal([]byte(`{
		"questions":[{
			"id":"pick-mode",
			"question":"Choose a mode",
			"header":"Mode",
			"options":[
				{"label":"Fast","description":"Optimize for speed"},
				{"label":"Safe","description":"Optimize for safety"}
			]
		}]
	}`))

	type result struct {
		res tools.ExecutionResult
		err error
	}
	ch := make(chan result, 1)
	go func() {
		res, err := toolrt.Execute(tools.ExecutionInput{
			CallID:    "call-1",
			Name:      "ask_user_question",
			AgentID:   "agent-1",
			Arguments: args,
		})
		ch <- result{res, err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Execute err: %v", r.err)
		}
		if r.res.IsError {
			t.Fatalf("Execute returned error result: %+v", r.res)
		}
		value, ok := r.res.Value.(map[string]any)
		if !ok {
			t.Fatalf("value = %T, want map[string]any", r.res.Value)
		}
		answers, ok := value["answers"].([]map[string]any)
		if !ok {
			t.Fatalf("answers = %T, want []map[string]any", value["answers"])
		}
		if len(answers) != 1 {
			t.Fatalf("len(answers) = %d, want 1", len(answers))
		}
		first := answers[0]
		if first["id"] != "pick-mode" {
			t.Errorf("answers[0].id = %v, want pick-mode", first["id"])
		}
		selected, _ := first["selected"].([]string)
		if len(selected) != 1 || selected[0] != "Fast" {
			t.Errorf("answers[0].selected = %v, want [Fast]", first["selected"])
		}
		// "custom" must be omitted when not set (matches dsh shape:
		// `...custom !== undefined ? { custom: answer.custom } : {}`).
		if _, hasCustom := first["custom"]; hasCustom {
			t.Errorf("custom key leaked into answer when not set: %v", first)
		}
		// And the rendered text block must contain the JSON-marshaled
		// answer — the dsh render parity.
		if len(r.res.Content) != 1 || r.res.Content[0].Text == "" {
			t.Fatalf("content = %+v, want one non-empty text block", r.res.Content)
		}
		if !strings.Contains(r.res.Content[0].Text, `"selected"`) || !strings.Contains(r.res.Content[0].Text, "Fast") {
			t.Errorf("rendered text missing 'selected'/'Fast': %q", r.res.Content[0].Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Execute did not return within 2s — ask() blocked forever")
	}
	_ = uq
}

// TestExecuteEmptyQuestionsRejected covers the fast-fail path: a model
// that emits `{"questions":[]}` (or omits the field) must surface a
// clear error rather than blocking on a no-answerer waterfall.
func TestExecuteEmptyQuestionsRejected(t *testing.T) {
	_, toolrt, _ := mountRig(t)
	cases := []struct {
		name string
		args string
	}{
		{"empty array", `{"questions":[]}`},
		{"missing questions", `{}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := toolrt.Execute(tools.ExecutionInput{
				CallID:    "call-empty",
				Name:      "ask_user_question",
				AgentID:   "agent-1",
				Arguments: losslessjson.MustUnmarshal([]byte(c.args)),
			})
			if err != nil {
				return // top-level error path also acceptable
			}
			if !res.IsError {
				t.Fatalf("Execute = %+v, want IsError=true", res)
			}
			if !strings.Contains(res.Error, "at least one question") {
				t.Errorf("error = %q, want phrase 'at least one question'", res.Error)
			}
		})
	}
}

// TestExecuteMissingIDOrQuestionRejected covers per-item validation:
// the model-facing question parser requires non-empty id and question.
func TestExecuteMissingIDOrQuestionRejected(t *testing.T) {
	_, toolrt, _ := mountRig(t)
	cases := []struct {
		name string
		args string
	}{
		{"missing id", `{"questions":[{"question":"Q?"}]}`},
		{"empty id", `{"questions":[{"id":"","question":"Q?"}]}`},
		{"missing question", `{"questions":[{"id":"q1"}]}`},
		{"empty question", `{"questions":[{"id":"q1","question":""}]}`},
		{"option missing label", `{"questions":[{"id":"q","question":"Q?","options":[{"description":"no label"}]}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			// Use the Ask signal path so a malformed item surfaces as an
			// error rather than blocking — Service.Ask would otherwise
			// hang waiting on an answerer that is never installed.
			res, err := toolrt.Execute(tools.ExecutionInput{
				CallID:    "call-bad",
				Name:      "ask_user_question",
				AgentID:   "agent-1",
				Arguments: losslessjson.MustUnmarshal([]byte(c.args)),
				Signal:    ctx,
			})
			if err != nil {
				return
			}
			if !res.IsError {
				t.Fatalf("Execute = %+v, want IsError=true (test name=%s)", res, c.name)
			}
		})
	}
}
