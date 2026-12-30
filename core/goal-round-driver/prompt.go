// Package goalrounddriver is the Go port of @deepseek-ai/dsh-goal-round-driver:
// the auto-continue loop that keeps one same-session goal moving until
// it hits the round budget, gets blocked, completes, or the user pauses
// it. The driver installs itself as a cordis plugin and reads/writes
// through the public goal, agent, and session seams.
//
// Phase 3b-γ-1 lands the foundation: state model, prompt template,
// pre-step reservation fence, and unit tests. The full drive loop
// (requestDrive + agent.followup enqueue) ships in Phase 3b-γ-2.
package goalrounddriver

import (
	"encoding/json"
	"fmt"

	"go-harness/core/goal"
	"go-harness/llm/llm"
)

// renderGoalRoundPrompt builds the model-visible continuation block
// the driver sends to the agent's inbox for one round (dsh
// packages/goal/goal-round-driver/src/prompt.ts).
//
// The text is wrapped in <goal_round>...</goal_round> so the front-end
// can recognize and fold the synthetic message into the conversation
// (ui-goal:web-frontend/packages/client/ui-goal/src/client/... renders
// the round counter on the user's behalf).
//
// round is the next positive round number; the model sees its position
// in the cap ("Round: N/maxGoalRounds").
func renderGoalRoundPrompt(view goal.GoalView, round int) []llm.ContentBlock {
	objJSON, _ := json.Marshal(view.Snapshot.Objective)
	body := fmt.Sprintf(
		"<goal_round>\n"+
			"Objective: %s\n"+
			"Round: %d/%d\n\n"+
			"Continue working toward the objective in this same session. "+
			"Treat the current workspace, tool results, and durable session "+
			"state as authoritative; inspect them instead of assuming earlier "+
			"narration is still current. Make concrete progress and verify the "+
			"result. Before claiming completion, gather evidence that the whole "+
			"objective is achieved, read the current goal, and mark it complete. "+
			"If work remains, leave the goal active for the next round. Follow "+
			"the configured goal-tool policy before reporting a blocker.\n"+
			"</goal_round>",
		string(objJSON), round, view.Snapshot.MaxGoalRounds,
	)
	return []llm.ContentBlock{{
		Type: llm.BlockText,
		Text: body,
	}}
}
