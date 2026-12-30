// Package exitplanmode is the Go port of the @deepseek-ai/dsh-plan-mode
// `exit_plan_mode` tool (packages/plan/plan-mode/src/index.ts:271-359):
// the model-facing submit-and-review surface. The tool stays registered
// while plan mode is inactive so the request tool catalog is stable
// across transitions (dsh invariant — the prompt section is what
// changes, not the tool list).
//
// The tool asks a plan-review question via ctx.userQuestions.ask; the
// answerer is a session controller / future user-questions-controller
// that pushes the pending question to the Web composer. A capable UI
// renders the intent.kind='plan-review' question as a custom review
// card (PlanReviewPanel.tsx), but the wire shape is identical to a
// generic multi-option question.
package exitplanmode

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	planmode "go-harness/core/plan-mode"
	"go-harness/core/tools"
	"go-harness/core/user-questions"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// PluginName is the cordis plugin name.
const PluginName = "exit-plan-mode"

// headingPattern matches the plan's first markdown heading (any
// level). The dsh regex is `^#{1,6}\s+\S` — required, non-empty
// heading that names the plan. We allow leading whitespace and trim
// it in code (Go's `(?m)^` only matches true line starts).
var headingPattern = regexp.MustCompile(`(?m)^\s*#{1,6}\s+(\S.*?)\s*$`)

// exitDescription is the dsh EXIT_DESCRIPTION.
const exitDescription = "Use only in plan mode. Present your plan for the user's review and, on approval, leave plan mode. " +
	"Send the COMPLETE plan as markdown, starting with a # heading that names it. " +
	"The user may approve (carry out the plan from your next step) or keep " +
	"planning — their feedback comes back in the tool result; revise and present again."

// exitParams is the JSON schema for exit_plan_mode arguments.
func exitParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{
			"plan":{
				"type":"string",
				"description":"The complete plan, as markdown, starting with a # heading that names it."
			}
		},
		"required":["plan"]
	}`))
}

// firstHeading returns the plan's first markdown heading, or "" when
// it has none.
func firstHeading(plan string) string {
	m := headingPattern.FindStringSubmatch(plan)
	if m == nil {
		return ""
	}
	return m[1]
}

// FirstHeadingForTest exposes firstHeading to the test package.
func FirstHeadingForTest(plan string) string { return firstHeading(plan) }

// StartsWithHeadingForTest exposes startsWithHeading to the test package.
func StartsWithHeadingForTest(plan string) bool { return startsWithHeading(plan) }

// Plugin wires the exit_plan_mode tool into the tools runtime. The
// userQuestions + planMode deps are optional and resolved at call time:
// cordis.yml mounts this plugin before plan-mode, so an Apply-time lookup
// saw no controller and an approved review silently never left plan mode.
// A nil service at call time surfaces a "missing channel" error. The hard inject is `tools` + `agents` —
// the loader waits for both to be available before running Apply, so
// the toolset's agent registry is non-nil at every runtime call. (If
// only `tools` is injected, the toolset may build before the agent
// registry is provided, and exit_plan_mode then errors with
// "requires a calling agent" even when the agent does exist.)
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"tools", "agents"},
		Apply: func(ctx *cordis.Context, _ any) error {
			toolrt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return fmt.Errorf("%s: tools runtime missing", PluginName)
			}
			agents, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			t := &toolset{ctx: ctx, agents: agents}
			_, err := toolrt.Register(&tools.ToolDefinition{
				Name:        planmode.ExitPlanModeToolName,
				Description: exitDescription,
				// dsh ToolDefinition.presentCall.title →
				// firstHeading(args.plan) ?? "Plan" is context-
				// dependent (computed from the call's args). The
				// static DisplayTitle can't express that — see
				// TODO in tools.go:ToolDefinition. The FE renders
				// "Plan" as the static fallback so the tool card
				// stays readable until the runtime hook lands.
				DisplayTitle: "Plan",
				Parameters:   exitParams(),
				Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
					return t.execute(args, rc)
				},
				Render: renderExitResult,
			})
			return err
		},
	}
}

func init() { loader.Register(PluginName, Plugin()) }

// toolset holds the dependencies the exit_plan_mode tool needs. The
// optional services are looked up per call through ctx (see Plugin).
type toolset struct {
	ctx    *cordis.Context
	agents *agent.AgentRegistry
}

func (t *toolset) planModeCtl() *planmode.Controller {
	c, _ := cordis.GetAs[*planmode.Controller](t.ctx, planmode.ServiceName)
	return c
}

func (t *toolset) userQuestions() *userquestions.Service {
	s, _ := cordis.GetAs[*userquestions.Service](t.ctx, userquestions.ServiceName)
	return s
}

// execute runs the model-supplied plan through the user-questions
// review gate. Mirrors dsh exit_plan_mode.execute (plan-mode/src/
// index.ts:287-346).
func (t *toolset) execute(args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	a := t.resolveAgent(rc.AgentID)
	if a == nil {
		return nil, fmt.Errorf("%s: requires a calling agent (no session to switch)", planmode.ExitPlanModeToolName)
	}
	// Read the plan argument.
	rec, _ := args.(map[string]any)
	plan, _ := rec["plan"].(string)
	if !startsWithHeading(plan) {
		return nil, fmt.Errorf("%s: requires a non-empty markdown plan starting with a # heading",
			planmode.ExitPlanModeToolName)
	}
	planMode := t.planModeCtl()
	if planMode != nil {
		// dsh parity (plan-mode/src/index.ts:333-335): the plan-review
		// may outlive the plan-mode fiber. When the controller has
		// been disposed (HMR / plugin reload), its pre-step listener
		// is no longer attached, so an approved SetWithNarration
		// would silently drop the queued intent. Fail fast instead —
		// the model can present the plan again on a fresh fiber.
		if planMode.Disposed() {
			return nil, fmt.Errorf("%s: the plan-mode service was reloaded while the plan was under review; present the plan again",
				planmode.ExitPlanModeToolName)
		}
		// Reject the call when plan mode is not active (the prompt
		// section is what makes the tool available; the tool itself
		// is a stable entry but the model should not call it outside
		// plan mode).
		active, _ := planMode.Get(a)
		if !active {
			return nil, fmt.Errorf("%s: is only available in plan mode", planmode.ExitPlanModeToolName)
		}
	}
	uq := t.userQuestions()
	if uq == nil {
		return nil, fmt.Errorf("no user-questions channel is available to review the plan; " +
			"ask the user to switch the session mode instead")
	}
	answer, err := uq.Ask(userquestions.AskUserQuestionRequest{
		Questions: []userquestions.AskUserQuestionItem{
			{
				ID:       planmode.PlanReviewID,
				Header:   "Plan review",
				Question: "Approve this plan and leave plan mode?",
				Detail:   plan,
				Options: []userquestions.AskUserQuestionOption{
					{Label: planmode.ApproveLabel, Description: "Leave plan mode; the plan is carried out from the next step."},
					{Label: planmode.KeepPlanningLabel, Description: "Stay in plan mode; feedback goes back to the model."},
				},
				Intent: &userquestions.AskUserQuestionIntent{
					Kind:    "plan-review",
					Approve: planmode.ApproveLabel,
				},
			},
		},
		AgentID: rc.AgentID,
		Signal:  rc.Signal,
	})
	if err != nil {
		// A dismissed review (UserQuestionError code ErrCodeAskCancelled)
		// means the user took the turn back; surface a friendly
		// "stay in plan mode" message.
		var uqe *userquestions.UserQuestionError
		if asUQE(err, &uqe) && uqe.Code == userquestions.ErrCodeAskCancelled {
			return nil, fmt.Errorf("the user dismissed the plan review to speak instead; " +
				"stay in plan mode, stop here, and wait for their message")
		}
		return nil, err
	}
	// Find the review answer.
	item := userquestions.FindAnswer(*answer, planmode.PlanReviewID)
	if item == nil || len(item.Selected) != 1 || item.Selected[0] != planmode.ApproveLabel || item.Custom != "" {
		feedback := ""
		if item != nil {
			feedback = item.Custom
		}
		if feedback == "" {
			return nil, fmt.Errorf("the user chose to keep planning; revise the plan and present it again")
		}
		return nil, fmt.Errorf("the user chose to keep planning; their feedback: %s", feedback)
	}
	// Approved: silently queue a leave-plan-mode selection. The
	// controller's pre-step listener appends plan/mode on the next
	// accepted in-turn pre-step, before its request assembly.
	if planMode != nil {
		// Use SetWithNarration(_, false) so the pending intent is
		// tagged narrate=false — the tool's rendered result already
		// tells the model "plan mode exited; carry out the plan
		// starting with your next step", so the pre-step listener
		// must not prepend a redundant user-switch notice
		// (dsh plan-mode/src/index.ts:344-348).
		_ = planMode.SetWithNarration(a, false, false)
	}
	return map[string]any{"approved": true}, nil
}

// startsWithHeading reports whether plan's first non-blank line is a
// # heading followed by a non-whitespace character.
func startsWithHeading(plan string) bool {
	trimmed := strings.TrimLeft(plan, " \t\n\r")
	if !strings.HasPrefix(trimmed, "#") {
		return false
	}
	// Skip the leading #+ and require a non-whitespace character
	// (dsh: /^#\s+\S/).
	rest := strings.TrimLeft(trimmed, "#")
	if rest == "" || rest[0] != ' ' {
		return false
	}
	rest = strings.TrimLeft(rest, " \t")
	return rest != ""
}

// resolveAgent looks up the live agent for the tool call's
// RunContext-supplied AgentID. Returns nil when the agent is absent.
func (t *toolset) resolveAgent(agentID string) agent.Agent {
	if t.agents == nil {
		return nil
	}
	a, _ := t.agents.Get(agentID)
	return a
}

// renderExitResult turns the canonical value into model-facing content.
// dsh `output.render` returns one text block: "Plan approved — plan
// mode exited; carry out the plan starting with your next step."
func renderExitResult(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
	return []llm.ContentBlock{
		llm.NewTextBlock("Plan approved — plan mode exited; carry out the plan starting with your next step."),
	}, nil
}

// asUQE is a tiny shim around errors.As to keep imports minimal.
func asUQE(err error, target any) bool {
	if err == nil {
		return false
	}
	if uqe, ok := err.(*userquestions.UserQuestionError); ok {
		if p, ok := target.(**userquestions.UserQuestionError); ok {
			*p = uqe
			return true
		}
	}
	return false
}
