package tokenmeter

// contextPressure projection unit (dsh @deepseek-ai/dsh-token-meter
// usage-projection.ts contextPressureProjectionDefinition). Independent
// last-wins slots: the newest provider usage sample supplies the numerator
// (prompt-side: input + cache read + cache write), the newest
// `request/context` record the denominator (contextWindow). A running
// surface-token total rides alongside so `projectedTokens` — the sample plus
// the surface's signed movement since it was taken — answers for the next
// request rather than the last one. The browser's composer context meter
// renders nothing without this key.
//
// Go deviation (same as contextBreakdown): go-harness logs no shadow-price
// claims on compaction, so a surface replace folds with zero delta (dsh's
// "replacement without a claim preserves the previous total").

import (
	"encoding/json"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// ContextPressureKey is the projection key (dsh contextPressure).
const ContextPressureKey = "contextPressure"

// ContextPressureState is the fold state (dsh ContextPressureState minus the
// shadow-price claim, which Go never arms).
type ContextPressureState struct {
	ContextWindow        *int `json:"contextWindow,omitempty"`
	PressureTokens       *int `json:"pressureTokens,omitempty"`
	SurfaceTokens        int  `json:"surfaceTokens"`
	SampledSurfaceTokens *int `json:"sampledSurfaceTokens,omitempty"`
}

// ContextPressureProjectionDef returns the unit registered by Plugin.Apply.
func ContextPressureProjectionDef() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ContextPressureKey,
		StateVersion: 5,
		Init:         func(session.Header) any { return &ContextPressureState{} },
		Apply:        applyContextPressure,
		View:         viewContextPressure,
	}
}

// pressureStateOf accepts the live pointer or a checkpoint row decoded from
// JSON.
func pressureStateOf(state any) (*ContextPressureState, bool) {
	if st, ok := state.(*ContextPressureState); ok {
		return st, true
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, false
	}
	var st ContextPressureState
	if json.Unmarshal(raw, &st) != nil {
		return nil, false
	}
	return &st, true
}

func intPtr(v int) *int { return &v }

func sameIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// usageOf is the usage one durable assistant settlement reports: data.usage
// on assistant/message, else the last usage chunk embedded in the stream of
// an assistant/message or assistant/attempt (dsh usageOf).
func usageOf(ev session.Event) (TokenUsageBuckets, bool) {
	if ev.Type != "assistant/message" && ev.Type != "assistant/attempt" {
		return TokenUsageBuckets{}, false
	}
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return TokenUsageBuckets{}, false
	}
	if ev.Type == "assistant/message" {
		if u, ok := data["usage"].(map[string]any); ok {
			return bucketsFromMap(u), true
		}
	}
	stream, _ := data["stream"].([]any)
	for i := len(stream) - 1; i >= 0; i-- {
		rec, _ := stream[i].(map[string]any)
		if rec["type"] != "chunk" {
			continue
		}
		chunk, _ := rec["chunk"].(map[string]any)
		if chunk["type"] != "usage" {
			continue
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			return bucketsFromMap(u), true
		}
	}
	return TokenUsageBuckets{}, false
}

func applyContextPressure(state any, ev session.Event) any {
	st, ok := pressureStateOf(state)
	if !ok {
		return state
	}
	next := *st
	changed := false
	if ev.Type == "request/context" {
		var window *int
		if data, ok := ev.Data.(map[string]any); ok {
			if w, ok := toInt(data["contextWindow"]); ok && w > 0 {
				window = intPtr(w)
			}
		}
		if !sameIntPtr(window, next.ContextWindow) {
			next.ContextWindow = window
			changed = true
		}
	}
	// The sample is stamped before the same event joins the surface, so an
	// assistant/message anchors against the surface its own request saw.
	if u, ok := usageOf(ev); ok {
		pressure := u.UncachedInputTokens + u.CacheReadTokens + u.CacheWriteTokens
		if next.PressureTokens == nil || *next.PressureTokens != pressure ||
			next.SampledSurfaceTokens == nil || *next.SampledSurfaceTokens != next.SurfaceTokens {
			next.PressureTokens = intPtr(pressure)
			next.SampledSurfaceTokens = intPtr(next.SurfaceTokens)
			changed = true
		}
	}
	if !isSurfaceReplace(ev) {
		if delta := estimateSurfaceDelta(ev); delta != 0 {
			next.SurfaceTokens += delta
			changed = true
		}
	}
	if !changed {
		return state
	}
	return &next
}

func viewContextPressure(state any) any {
	st, ok := pressureStateOf(state)
	if !ok {
		return nil
	}
	view := map[string]any{}
	if st.ContextWindow != nil {
		view["contextWindow"] = *st.ContextWindow
	}
	if st.PressureTokens != nil {
		view["pressureTokens"] = *st.PressureTokens
		if st.SampledSurfaceTokens != nil {
			view["projectedTokens"] = max(0, *st.PressureTokens+st.SurfaceTokens-*st.SampledSurfaceTokens)
		}
	}
	return view
}
