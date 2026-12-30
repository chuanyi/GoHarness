package tokenmeter

// tokenUsage projection unit (dsh @deepseek-ai/dsh-token-meter
// usage-projection.ts). Folds provider-reported TokenUsage across the
// complete durable log; the view is the disjoint cumulative buckets
// (uncachedInputTokens / outputTokens / cacheReadTokens /
// cacheWriteTokens). A repeated sample for the same (turn, step)
// replaces the earlier value (no double count); a usage chunk carries
// an early sample and the assistant/message that finalizes the same
// step overwrites it.
//
// Events consumed:
//   - `assistant/chunk` with chunk.type == "usage": early sample
//   - `assistant/message` with data.usage: final sample (overrides
//     chunk sample for the same step)
//   - `llm/retry-started` (future seam): clears the last slot so the
//     retried attempt contributes a fresh billable entry.
//
// The contextPressure unit lives in projection_pressure.go.

import (
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// TokenUsageState is the per-session fold state for tokenUsage.
type TokenUsageState struct {
	// Totals is the disjoint cumulative token count.
	Totals TokenUsageBuckets
	// Last is the most recent step's billing slot (early sample from
	// `assistant/chunk` or finalized by `assistant/message`). nil until
	// the first usage report.
	Last *StepUsage
}

// TokenUsageBuckets is the disjoint token accounting (dsh
// TokenUsageProjection). Reasoning tokens are included in
// OutputTokens — they are not double-counted here. All four fields are
// required numbers on the wire: the client sums the input buckets, so an
// omitted zero bucket rendered the stats pill as "NaNM tok".
type TokenUsageBuckets struct {
	UncachedInputTokens int `json:"uncachedInputTokens"`
	OutputTokens        int `json:"outputTokens"`
	CacheReadTokens     int `json:"cacheReadTokens"`
	CacheWriteTokens    int `json:"cacheWriteTokens"`
}

// StepUsage is one step's billing entry.
type StepUsage struct {
	Turn    int               `json:"turn"`
	Step    int               `json:"step"`
	Buckets TokenUsageBuckets `json:"buckets"`
}

// TokenUsageProjectionView is the wire shape served to the client.
type TokenUsageProjectionView = TokenUsageBuckets

// TokenUsageProjectionDef returns the projection definition for
// `tokenUsage`. The unit is registered on the session-projection
// registry by `Plugin.Apply`.
func TokenUsageProjectionDef() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "tokenUsage",
		StateVersion: 2,
		Init: func(_ session.Header) any {
			return &TokenUsageState{}
		},
		Apply: applyTokenUsage,
		View:  viewTokenUsage,
	}
}

// applyTokenUsage folds one event into the previous state.
func applyTokenUsage(state any, ev session.Event) any {
	st, ok := state.(*TokenUsageState)
	if !ok {
		// Defensive: a misconfigured registry may pass a wrong type.
		return state
	}
	switch ev.Type {
	case "assistant/chunk":
		// Early sample: chunk.Type=="usage".
		ch, ok := ev.Data.(map[string]any)
		if !ok {
			return state
		}
		chunk, ok := ch["chunk"].(map[string]any)
		if !ok {
			return state
		}
		if chunk["type"] != string(llm.ChunkUsage) {
			return state
		}
		usageMap, ok := chunk["usage"].(map[string]any)
		if !ok {
			return state
		}
		turn, _ := toInt(ch["turn"])
		step, _ := toInt(ch["step"])
		return updateUsageState(st, turn, step, bucketsFromMap(usageMap))
	case "assistant/message":
		data, ok := ev.Data.(map[string]any)
		if !ok {
			return state
		}
		usageAny, present := data["usage"]
		if !present || usageAny == nil {
			return state
		}
		usageMap, ok := usageAny.(map[string]any)
		if !ok {
			return state
		}
		turn, _ := toInt(data["turn"])
		step, _ := toInt(data["step"])
		return updateUsageState(st, turn, step, bucketsFromMap(usageMap))
	case "llm/retry-started":
		// Future extension: a retry closes the previous step's slot
		// so the retried attempt adds a fresh entry. go-harness's
		// agent-loop does not yet emit this event; the case is here
		// for forward compatibility.
		if st.Last != nil {
			turn, step := turnStepOf(ev)
			if sameStep(st.Last, turn, step) {
				return &TokenUsageState{Totals: st.Totals}
			}
		}
		return state
	default:
		return state
	}
}

// updateUsageState merges one step's usage into the running totals.
// Same (turn, step) with identical buckets is a no-op (idempotent
// replay). Same step with different buckets adjusts the totals by the
// delta (no double count). A new step (or first ever sample) adds the
// new buckets to the totals and starts a fresh slot. This mirrors
// dsh `addReplacing(totals, previous, next)` where `previous` is
// `undefined` for a new step — the unit totals every sample exactly
// once, then corrects in place when the same step's slot is updated.
func updateUsageState(st *TokenUsageState, turn, step int, next TokenUsageBuckets) *TokenUsageState {
	if st.Last != nil && sameStep(st.Last, turn, step) {
		if bucketsEqual(st.Last.Buckets, next) {
			return st
		}
		// Replace within the same step: totals adjust by the delta.
		diff := subtractBuckets(next, st.Last.Buckets)
		totals := addBuckets(st.Totals, diff)
		return &TokenUsageState{Totals: totals, Last: &StepUsage{Turn: turn, Step: step, Buckets: next}}
	}
	// New step (or first ever): add the new buckets to the totals.
	totals := addBuckets(st.Totals, next)
	return &TokenUsageState{Totals: totals, Last: &StepUsage{Turn: turn, Step: step, Buckets: next}}
}

// viewTokenUsage serves the cumulative totals.
func viewTokenUsage(state any) any {
	st, ok := state.(*TokenUsageState)
	if !ok {
		return nil
	}
	return st.Totals
}

// bucketsFromMap reads a usage map (losslessjson.Value shape).
func bucketsFromMap(m map[string]any) TokenUsageBuckets {
	out := TokenUsageBuckets{}
	if v, ok := toInt(m["inputTokens"]); ok {
		out.UncachedInputTokens = v
	}
	if v, ok := toInt(m["outputTokens"]); ok {
		out.OutputTokens = v
	}
	if v, ok := toInt(m["cacheReadTokens"]); ok {
		out.CacheReadTokens = v
	}
	if v, ok := toInt(m["cacheWriteTokens"]); ok {
		out.CacheWriteTokens = v
	}
	return out
}

// bucketsEqual reports whether two bucket snapshots are identical.
func bucketsEqual(a, b TokenUsageBuckets) bool {
	return a.UncachedInputTokens == b.UncachedInputTokens &&
		a.OutputTokens == b.OutputTokens &&
		a.CacheReadTokens == b.CacheReadTokens &&
		a.CacheWriteTokens == b.CacheWriteTokens
}

// subtractBuckets returns a-b per field.
func subtractBuckets(a, b TokenUsageBuckets) TokenUsageBuckets {
	return TokenUsageBuckets{
		UncachedInputTokens: a.UncachedInputTokens - b.UncachedInputTokens,
		OutputTokens:        a.OutputTokens - b.OutputTokens,
		CacheReadTokens:     a.CacheReadTokens - b.CacheReadTokens,
		CacheWriteTokens:    a.CacheWriteTokens - b.CacheWriteTokens,
	}
}

// addBuckets returns a+b per field.
func addBuckets(a, b TokenUsageBuckets) TokenUsageBuckets {
	return TokenUsageBuckets{
		UncachedInputTokens: a.UncachedInputTokens + b.UncachedInputTokens,
		OutputTokens:        a.OutputTokens + b.OutputTokens,
		CacheReadTokens:     a.CacheReadTokens + b.CacheReadTokens,
		CacheWriteTokens:    a.CacheWriteTokens + b.CacheWriteTokens,
	}
}

// sameStep reports whether the stored slot matches the new attempt.
func sameStep(s *StepUsage, turn, step int) bool {
	return s.Turn == turn && s.Step == step
}

// turnStepOf pulls the (turn, step) from an event.
func turnStepOf(ev session.Event) (int, int) {
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return 0, 0
	}
	t, _ := toInt(data["turn"])
	s, _ := toInt(data["step"])
	return t, s
}

// toInt coerces a losslessjson.Value number to int. Delegates to
// losslessjson.Int (handles json.Number, int, int64, float64).
func toInt(v any) (int, bool) {
	return losslessjson.Int(v)
}
