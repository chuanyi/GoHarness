// Package sessionstats is the Go port of @deepseek-ai/dsh-session-stats:
// the `sessionStats` projection unit, a pure fold of step boundaries,
// embedded assistant streams, tool pairs, and assembled assistant messages
// into whole-log turn / step counts and wall times. The browser's stats
// pills read it so paging and compaction do not change the figures; without
// it they fall back to counting the loaded window.
//
// `step/end` is the counted step event (the loop appends exactly one per
// entered step). Model time is `step/start` → `assistant/message`; first
// token is the first token delta of the step's stream (surviving an in-step
// retry through `assistant/attempt`); decode spans first token → assembled
// message on steps that report output tokens; tool time pairs `tool/call` →
// `tool/result` by callId.
package sessionstats

import (
	"encoding/json"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/util/losslessjson"
)

// ProjectionKey is the wire key (dsh sessionStats).
const ProjectionKey = "sessionStats"

// OpenStep is the open step's boundary facts.
type OpenStep struct {
	Turn           int    `json:"turn"`
	Step           int    `json:"step"`
	StartTime      int64  `json:"startTime"`
	FirstTokenTime *int64 `json:"firstTokenTime"`
}

// State is the fold state: the totals plus the in-flight boundaries they
// accrue from (dsh SessionStatsState).
type State struct {
	Turns        int              `json:"turns"`
	Steps        int              `json:"steps"`
	LlmMs        int64            `json:"llmMs"`
	ToolMs       int64            `json:"toolMs"`
	TtftMs       int64            `json:"ttftMs"`
	TtftSteps    int              `json:"ttftSteps"`
	DecodeMs     int64            `json:"decodeMs"`
	DecodeTokens int64            `json:"decodeTokens"`
	LastTurn     *int             `json:"lastTurn"`
	OpenStep     *OpenStep        `json:"openStep"`
	PendingCalls map[string]int64 `json:"pendingCalls"`
}

// View is the wire value (dsh SessionStatsProjection).
type View struct {
	Turns        int   `json:"turns"`
	Steps        int   `json:"steps"`
	LlmMs        int64 `json:"llmMs"`
	ToolMs       int64 `json:"toolMs"`
	TtftMs       int64 `json:"ttftMs"`
	TtftSteps    int   `json:"ttftSteps"`
	DecodeMs     int64 `json:"decodeMs"`
	DecodeTokens int64 `json:"decodeTokens"`
}

// Definition returns the projection unit.
func Definition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ProjectionKey,
		StateVersion: 1,
		Init:         func(session.Header) any { return &State{PendingCalls: map[string]int64{}} },
		Apply:        apply,
		View:         view,
	}
}

// stateOf accepts the live pointer or a checkpoint row decoded from JSON.
func stateOf(state any) (*State, bool) {
	if st, ok := state.(*State); ok {
		return st, true
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, false
	}
	var st State
	if json.Unmarshal(raw, &st) != nil {
		return nil, false
	}
	if st.PendingCalls == nil {
		st.PendingCalls = map[string]int64{}
	}
	return &st, true
}

func toInt64(v any) (int64, bool) {
	n, ok := losslessjson.Int(v)
	return int64(n), ok
}

func turnStep(data map[string]any) (int, int) {
	t, _ := losslessjson.Int(data["turn"])
	s, _ := losslessjson.Int(data["step"])
	return t, s
}

func clone(st *State) *State {
	next := *st
	return &next
}

func nonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func apply(state any, ev session.Event) any {
	st, ok := stateOf(state)
	if !ok {
		return state
	}
	data, _ := ev.Data.(map[string]any)
	switch ev.Type {
	case "step/start":
		turn, step := turnStep(data)
		next := clone(st)
		next.OpenStep = &OpenStep{Turn: turn, Step: step, StartTime: ev.Time}
		return next
	case "assistant/attempt":
		open := st.OpenStep
		turn, step := turnStep(data)
		if open == nil || open.Turn != turn || open.Step != step || open.FirstTokenTime != nil {
			return state
		}
		first, ok := FirstTokenTime(data["stream"])
		if !ok {
			return state
		}
		next := clone(st)
		o := *open
		o.FirstTokenTime = &first
		next.OpenStep = &o
		return next
	case "assistant/message":
		open := st.OpenStep
		turn, step := turnStep(data)
		if open == nil || open.Turn != turn || open.Step != step {
			return state
		}
		var firstToken *int64
		if open.FirstTokenTime != nil {
			firstToken = open.FirstTokenTime
		} else if first, ok := FirstTokenTime(data["stream"]); ok {
			firstToken = &first
		}
		next := clone(st)
		next.LlmMs += nonNeg(ev.Time - open.StartTime)
		next.OpenStep = nil
		if firstToken != nil {
			next.TtftMs += nonNeg(*firstToken - open.StartTime)
			next.TtftSteps++
			if usage, ok := data["usage"].(map[string]any); ok {
				if out, ok := toInt64(usage["outputTokens"]); ok && out >= 0 {
					next.DecodeMs += nonNeg(ev.Time - *firstToken)
					next.DecodeTokens += out
				}
			}
		}
		return next
	case "tool/call":
		id, _ := data["callId"].(string)
		next := clone(st)
		next.PendingCalls = make(map[string]int64, len(st.PendingCalls)+1)
		for k, v := range st.PendingCalls {
			next.PendingCalls[k] = v
		}
		next.PendingCalls[id] = ev.Time
		return next
	case "tool/result":
		msg, _ := data["message"].(map[string]any)
		src, _ := msg["source"].(map[string]any)
		id, _ := src["callId"].(string)
		dispatched, ok := st.PendingCalls[id]
		if !ok {
			return state
		}
		next := clone(st)
		next.PendingCalls = make(map[string]int64, len(st.PendingCalls))
		for k, v := range st.PendingCalls {
			if k != id {
				next.PendingCalls[k] = v
			}
		}
		next.ToolMs += nonNeg(ev.Time - dispatched)
		return next
	case "step/end":
		turn, _ := turnStep(data)
		next := clone(st)
		if st.LastTurn == nil || *st.LastTurn != turn {
			next.Turns++
		}
		next.Steps++
		next.LastTurn = &turn
		next.OpenStep = nil
		return next
	case "turn/end":
		// Results always land within their turn: drop the leftovers of a
		// canceled or failed turn instead of growing state forever.
		if len(st.PendingCalls) == 0 {
			return state
		}
		next := clone(st)
		next.PendingCalls = map[string]int64{}
		return next
	}
	return state
}

func view(state any) any {
	st, ok := stateOf(state)
	if !ok {
		return nil
	}
	return View{
		Turns: st.Turns, Steps: st.Steps, LlmMs: st.LlmMs, ToolMs: st.ToolMs,
		TtftMs: st.TtftMs, TtftSteps: st.TtftSteps, DecodeMs: st.DecodeMs, DecodeTokens: st.DecodeTokens,
	}
}

// FirstTokenTime is the time of the first token in one compact assistant
// stream (dsh assistantStreamFirstTokenTime): a raw chunk record counts when
// it is a non-empty text / reasoning delta or a tool-call delta with
// arguments or a name; a packed run counts at its first non-empty fragment,
// and a name-bearing tool-call run at its start.
func FirstTokenTime(stream any) (int64, bool) {
	records, _ := stream.([]any)
	for _, r := range records {
		rec, _ := r.(map[string]any)
		switch rec["type"] {
		case "chunk":
			chunk, _ := rec["chunk"].(map[string]any)
			if isTokenDelta(chunk) {
				if t, ok := toInt64(rec["time"]); ok {
					return t, true
				}
			}
		case "text-chunks", "reasoning-chunks", "tool-call-chunks":
			if t, ok := runFirstTokenTime(rec); ok {
				return t, true
			}
		}
	}
	return 0, false
}

func isTokenDelta(chunk map[string]any) bool {
	switch chunk["type"] {
	case "text-delta", "reasoning-delta":
		s, _ := chunk["text"].(string)
		return s != ""
	case "tool-call-delta":
		s, _ := chunk["argumentsDelta"].(string)
		_, named := chunk["name"]
		return s != "" || named
	}
	return false
}

func runFirstTokenTime(run map[string]any) (int64, bool) {
	time0, ok := toInt64(run["time0"])
	if !ok {
		return 0, false
	}
	key := "texts"
	if run["type"] == "tool-call-chunks" {
		if _, named := run["name"]; named {
			return time0, true
		}
		key = "args"
	}
	fragments, _ := run[key].([]any)
	dt, _ := run["dt"].([]any)
	t := time0
	for i, f := range fragments {
		if i > 0 && i-1 < len(dt) {
			d, _ := toInt64(dt[i-1])
			t += d
		}
		if s, _ := f.(string); s != "" {
			return t, true
		}
	}
	return 0, false
}

// Plugin registers the unit on the projection registry.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "session-stats",
		Inject: []string{sessionproj.ServiceName},
		Apply: func(ctx *cordis.Context, _ any) error {
			reg, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
			if !ok {
				return fmt.Errorf("session-stats: sessionProjections service missing")
			}
			dispose, err := reg.Register(Definition())
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					dispose()
					return nil
				}, nil
			})
		},
	}
}

func init() { loader.Register("session-stats", Plugin()) }
