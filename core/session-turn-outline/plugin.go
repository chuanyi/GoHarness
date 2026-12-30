// Package sessionturnoutline is the Go port of
// @deepseek-ai/dsh-session-turn-outline: the `turnOutline` projection unit,
// a pure fold of `turn/start` boundaries, first human prompts, and final
// assistant responses into the whole-log outline the chat rail renders for
// turns outside the browser's paged event window. Without it the rail lists
// only the loaded turns.
//
// Previews mirror the rail's loaded-turn previews: space-joined text
// blocks, collapsed whitespace, an ellipsis when clipped; one prompt line
// (50) and up to three response lines (120). Lengths count UTF-16 code units
// as JavaScript does.
package sessionturnoutline

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/util/losslessjson"
)

// ProjectionKey is the wire key (dsh turnOutline).
const ProjectionKey = "turnOutline"

const (
	promptPreviewLimit   = 50
	responsePreviewLimit = 120
)

// Entry is one outlined turn (dsh TurnOutlineEntry).
type Entry struct {
	Turn     int    `json:"turn"`
	Seq      int64  `json:"seq"`
	Prompt   string `json:"prompt"`
	Response string `json:"response"`
}

// State is the fold state (dsh TurnOutlineState).
type State struct {
	Turns []Entry `json:"turns"`
	Draft string  `json:"draft"`
}

// Definition returns the projection unit.
func Definition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ProjectionKey,
		StateVersion: 2,
		Init:         func(session.Header) any { return &State{Turns: []Entry{}} },
		Apply:        apply,
		View: func(state any) any {
			st, ok := stateOf(state)
			if !ok {
				return nil
			}
			return st.Turns
		},
	}
}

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
	if st.Turns == nil {
		st.Turns = []Entry{}
	}
	return &st, true
}

// withLast copies the turns with the last entry replaced.
func withLast(turns []Entry, last Entry) []Entry {
	out := make([]Entry, len(turns))
	copy(out, turns)
	out[len(out)-1] = last
	return out
}

func apply(state any, ev session.Event) any {
	st, ok := stateOf(state)
	if !ok {
		return state
	}
	data, _ := ev.Data.(map[string]any)
	switch ev.Type {
	case "turn/start":
		turn, _ := losslessjson.Int(data["turn"])
		// A boundary that does not advance the turn keeps the outline sorted.
		if n := len(st.Turns); n > 0 && turn <= st.Turns[n-1].Turn {
			return state
		}
		turns := make([]Entry, len(st.Turns), len(st.Turns)+1)
		copy(turns, st.Turns)
		return &State{Turns: append(turns, Entry{Turn: turn, Seq: ev.Seq}), Draft: ""}
	case "user/message":
		// Only the newest turn can still be waiting for its opening human
		// prompt; steering messages keep the first preview.
		src, _ := data["source"].(map[string]any)
		if src["kind"] != "user" {
			return state
		}
		n := len(st.Turns)
		if n == 0 || st.Turns[n-1].Prompt != "" {
			return state
		}
		prompt := preview(data["content"], promptPreviewLimit)
		if prompt == "" {
			return state
		}
		last := st.Turns[n-1]
		last.Prompt = prompt
		return &State{Turns: withLast(st.Turns, last), Draft: st.Draft}
	case "assistant/message":
		// Newest text-bearing message wins; the draft commits at turn/end.
		msg, _ := data["message"].(map[string]any)
		draft := preview(msg["content"], responsePreviewLimit)
		if draft == "" || draft == st.Draft {
			return state
		}
		return &State{Turns: st.Turns, Draft: draft}
	case "turn/end":
		if st.Draft == "" {
			return state
		}
		n := len(st.Turns)
		if n == 0 || st.Turns[n-1].Response == st.Draft {
			return &State{Turns: st.Turns, Draft: ""}
		}
		last := st.Turns[n-1]
		last.Response = st.Draft
		return &State{Turns: withLast(st.Turns, last), Draft: ""}
	}
	return state
}

// jsSpace is JavaScript's \s / trim set: WhiteSpace plus LineTerminator.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0xFEFF, 0x2028, 0x2029:
		return true
	}
	return unicode.Is(unicode.Zs, r)
}

// units / fromUnits convert to and from UTF-16 code units, the unit of
// JavaScript string length and slice.
func units(s string) []uint16 { return utf16.Encode([]rune(s)) }

func fromUnits(u []uint16) string { return string(utf16.Decode(u)) }

// preview space-joins text blocks, collapses whitespace, and caps at limit
// with a trailing ellipsis when clipped (dsh preview).
func preview(content any, limit int) string {
	blocks, _ := content.([]any)
	var text []uint16
	unread := false
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		if block["type"] != "text" {
			continue
		}
		if len(text) >= limit*2 {
			unread = true
			break
		}
		// Per-block bound: a multi-megabyte block is never joined whole.
		s, _ := block["text"].(string)
		u := units(s)
		clipped := len(u) > limit*2
		if clipped {
			u = u[:limit*2]
		}
		if len(text) > 0 {
			text = append(text, ' ')
		}
		text = append(text, u...)
		if clipped {
			unread = true
			break
		}
	}
	normalized := units(strings.TrimFunc(strings.Join(strings.FieldsFunc(fromUnits(text), jsSpace), " "), jsSpace))
	if len(normalized) > limit-1 {
		return strings.TrimRightFunc(fromUnits(normalized[:limit-1]), jsSpace) + "…"
	}
	if unread {
		return fromUnits(normalized) + "…"
	}
	return fromUnits(normalized)
}

// Plugin registers the unit on the projection registry.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "session-turn-outline",
		Inject: []string{sessionproj.ServiceName},
		Apply: func(ctx *cordis.Context, _ any) error {
			reg, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
			if !ok {
				return fmt.Errorf("session-turn-outline: sessionProjections service missing")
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

func init() { loader.Register("session-turn-outline", Plugin()) }
