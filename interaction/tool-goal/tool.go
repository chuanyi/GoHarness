// Package toolgoal is the Go port of @deepseek-ai/dsh-tool-goal: the
// model-facing `get_goal`, `create_goal`, and `update_goal` tools.
//
// Phase 3b-δ-1 lands the public surface and the helpers (output
// schema, parameters, descriptions, render, guidance text, ID mint).
// Phase 3b-δ-2 wires the three tool definitions into the tools
// runtime and adds the authority check.
package toolgoal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"go-harness/core/goal"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// DefaultBlockedAfterConsecutiveRounds is the deployment default for
// `blockedAfterConsecutiveRounds` (dsh config default 3).
const DefaultBlockedAfterConsecutiveRounds = 3

// getGoalDescription is the dsh-translated text for get_goal.
const getGoalDescription = "Read the current same-session goal, including its exact id/revision, objective, " +
	"phase, completed continuation rounds, round limit, blocker reason when present, and whether another " +
	"continuation is armed. Call this before updating a goal."

// createGoalDescription is the dsh-translated text for create_goal.
const createGoalDescription = "Create one persisted same-session completion goal when the current direct " +
	"human request is a long-running objective that should continue across autonomous goal rounds. You may " +
	"infer that intent without requiring the user to say \"create a goal\". Do not use this for trivial " +
	"single-turn work. Execution rejects non-human and subagent authority."

// updateGoalDescription is the dsh-translated text for update_goal.
const updateGoalDescription = "Update the exact current goal revision. edit, pause, and resume require a direct " +
	"top-level human request. During an automatic continuation of the current goal, complete and blocked " +
	"are also allowed. blocked is rejected before the configured minimum round count."

// GetGoalParams is the no-argument JSON schema used by get_goal.
func GetGoalParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{}}`))
}

// CreateGoalParams is the JSON schema for create_goal's arguments.
func CreateGoalParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{
			"objective":{"type":"string","description":"The concrete completion objective inferred from the direct human request."},
			"max_goal_rounds":{"type":"number","description":"Optional positive cap on automatic continuation rounds."}
		},
		"required":["objective"]
	}`))
}

// UpdateGoalParams is the JSON schema for update_goal's arguments.
func UpdateGoalParams() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(`{
		"type":"object",
		"properties":{
			"goal_id":{"type":"string"},
			"revision":{"type":"number"},
			"action":{"type":"string","enum":["edit","pause","resume","complete","blocked"]},
			"objective":{"type":"string"},
			"max_goal_rounds":{"type":"number"},
			"blocked_reason":{"type":"string"}
		},
		"required":["goal_id","revision","action"]
	}`))
}

// GoalValue serializes a goal view into the canonical oneOf shape:
// {goal:null} or {goal:{...}, activation}. Matches the dsh
// GOAL_VALUE_SCHEMA.
func GoalValue(view *goal.GoalView) losslessjson.Value {
	if view == nil {
		return map[string]any{"goal": nil}
	}
	snap := view.Snapshot
	out := map[string]any{
		"id":            string(snap.Ref.ID),
		"revision":      snap.Ref.Revision,
		"objective":     snap.Objective,
		"phase":         string(snap.Phase),
		"roundsStarted": view.RoundsStarted,
		"maxGoalRounds": snap.MaxGoalRounds,
	}
	if snap.BlockedReason != nil {
		out["blockedReason"] = map[string]any{
			"code":    snap.BlockedReason.Code,
			"message": snap.BlockedReason.Message,
		}
	}
	return map[string]any{
		"goal":       out,
		"activation": string(view.Activation),
	}
}

// RenderGoal renders the tool result as a single text block of
// JSON-encoded value (dsh pattern).
func RenderGoal(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
	buf, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return []llm.ContentBlock{{Type: llm.BlockText, Text: string(buf)}}, nil
}

// GuidanceText produces the dsh tool-goal system-prompt section text
// (paraphrased — the dsh text embeds the resolved threshold number).
func GuidanceText(blockedAfter int) string {
	return fmt.Sprintf(
		"Use goal tools for one long-running completion objective in the current session. "+
			"create_goal may infer goal intent from a direct human request in any language; do not "+
			"create a goal for routine single-turn work. Call get_goal before update_goal and copy its "+
			"exact goal_id and revision. After session resume or fork, an active goal is disarmed: when "+
			"a human asks to continue or resume in any wording or language, use update_goal action "+
			"resume to rearm it. Mark complete only when the objective is actually achieved. Mark "+
			"blocked only after the same blocking condition persists for at least %d "+
			"consecutive goal rounds, and report that concrete condition in blocked_reason; "+
			"difficulty, uncertainty, or useful remaining work is not blocked.",
		blockedAfter,
	)
}

// FreshGoalID returns a fresh "g_<16hex>" id. crypto/rand bytes get
// hex-encoded; the fold layer validates uniqueness via seenGoalIds.
func FreshGoalID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("g_%d", goal.NowMillis())
	}
	return "g_" + hex.EncodeToString(b[:])
}
