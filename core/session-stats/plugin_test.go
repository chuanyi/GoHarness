package sessionstats

import (
	"encoding/json"
	"testing"

	"go-harness/core/session"
)

func ev(typ string, time int64, data map[string]any) session.Event {
	return session.Event{Type: typ, Time: time, Data: data}
}

// TestSessionStatsFold pins dsh sessionStatsProjectionDefinition: step and
// turn counts from step/end, model time step/start → assistant/message,
// first token from the stream (surviving a retry via assistant/attempt),
// decode time on usage-reporting steps, and tool time by callId.
func TestSessionStatsFold(t *testing.T) {
	def := Definition()
	state := def.Init(session.Header{})
	textRun := func(time0 int64, texts ...any) []any {
		dt := make([]any, 0, len(texts))
		for range texts[1:] {
			dt = append(dt, int64(10))
		}
		return []any{map[string]any{"type": "text-chunks", "time0": time0, "index": 0, "dt": dt, "texts": texts}}
	}
	for _, e := range []session.Event{
		// Turn 1, step 1: an attempt (retry) carries the first token at 1150.
		ev("step/start", 1000, map[string]any{"turn": 1, "step": 1}),
		ev("assistant/attempt", 1200, map[string]any{"turn": 1, "step": 1, "stream": textRun(1140, "", "x")}),
		ev("assistant/message", 1500, map[string]any{"turn": 1, "step": 1, "stream": textRun(1400, "late"),
			"usage": map[string]any{"inputTokens": 5, "outputTokens": 30}}),
		ev("tool/call", 1600, map[string]any{"callId": "c1"}),
		ev("tool/result", 1850, map[string]any{"message": map[string]any{"source": map[string]any{"kind": "tool", "callId": "c1"}}}),
		ev("tool/result", 1900, map[string]any{"message": map[string]any{"source": map[string]any{"kind": "tool", "callId": "constructor"}}}),
		ev("step/end", 1900, map[string]any{"turn": 1, "step": 1}),
		// Turn 1, step 2: no stream token, no usage.
		ev("step/start", 2000, map[string]any{"turn": 1, "step": 2}),
		ev("assistant/message", 2100, map[string]any{"turn": 1, "step": 2, "stream": []any{}}),
		ev("step/end", 2100, map[string]any{"turn": 1, "step": 2}),
		ev("tool/call", 2200, map[string]any{"callId": "orphan"}),
		ev("turn/end", 2300, map[string]any{"turn": 1}),
		// Turn 2: a canceled step assembles no message.
		ev("step/start", 3000, map[string]any{"turn": 2, "step": 1}),
		ev("step/end", 3500, map[string]any{"turn": 2, "step": 1}),
	} {
		state = def.Apply(state, e)
	}
	raw, _ := json.Marshal(def.View(state))
	want := `{"turns":2,"steps":3,"llmMs":600,"toolMs":250,"ttftMs":150,"ttftSteps":1,"decodeMs":350,"decodeTokens":30}`
	if string(raw) != want {
		t.Fatalf("stats:\n got %s\nwant %s", raw, want)
	}
	if st := state.(*State); len(st.PendingCalls) != 0 {
		t.Fatalf("turn/end must drop orphan calls: %v", st.PendingCalls)
	}
}

func TestFirstTokenTime(t *testing.T) {
	for i, c := range []struct {
		stream []any
		want   int64
		ok     bool
	}{
		{[]any{map[string]any{"type": "chunk", "time": 5, "chunk": map[string]any{"type": "usage"}},
			map[string]any{"type": "chunk", "time": 7, "chunk": map[string]any{"type": "text-delta", "text": "a"}}}, 7, true},
		{[]any{map[string]any{"type": "tool-call-chunks", "time0": 9, "dt": []any{}, "args": []any{""}, "name": "read"}}, 9, true},
		{[]any{map[string]any{"type": "tool-call-chunks", "time0": 9, "dt": []any{3, 4}, "args": []any{"", "", "{"}}}, 16, true},
		{[]any{map[string]any{"type": "reasoning-chunks", "time0": 1, "dt": []any{}, "texts": []any{""}}}, 0, false},
	} {
		got, ok := FirstTokenTime(c.stream)
		if got != c.want || ok != c.ok {
			t.Errorf("case %d: got %d %v", i, got, ok)
		}
	}
}
