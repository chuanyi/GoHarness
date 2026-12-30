package session

// Fork seeds over an exact source-event prefix (dsh core/session fork.ts +
// repair.ts openTurnClosers with cause "forked") and the default fork cut
// (dsh session-controller latestCompletedPrefixBoundary).

import (
	"fmt"

	"go-harness/util/losslessjson"
)

// Recovery codes carried by synthetic closer tool results (dsh repair.ts).
const (
	ToolNotStartedCode     = "TOOL_NOT_STARTED"
	ToolOutcomeUnknownCode = "TOOL_OUTCOME_UNKNOWN"
)

// Model-visible wording of closer tool results (dsh repair.ts CLOSER_TEXT).
const (
	interruptedCallStartedText    = "The tool call was interrupted after it was recorded, but no result was durably recorded. Its outcome is unknown. Decide whether to retry from the tool semantics: retry only if the operation is read-only or idempotent; if it may have side effects, first verify external state or ask the user. Do not retry blindly."
	interruptedCallNotStartedText = "The tool call was interrupted before the Harness recorded it as started. Retry it if it is still needed."
	forkedCallStartedText         = "The history inherited by this branch records this tool call starting but does not include its result. The parent session may have completed it after the fork point. Decide whether to retry from the tool semantics: retry only if the operation is read-only or idempotent; if it may have side effects, first verify external state or ask the user. Do not retry blindly."
	forkedCallNotStartedText      = "The history inherited by this branch has no record of this tool call starting. The parent session may have executed it after the fork point. Decide whether to retry from the tool semantics: retry only if the operation is read-only or idempotent; if it may have side effects, first verify external state or ask the user. Do not retry blindly."
)

func toValue(v any) losslessjson.Value {
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		return nil
	}
	out, err := losslessjson.Unmarshal(raw)
	if err != nil {
		return nil
	}
	return out
}

// LatestCompletedPrefixBoundary is the default fork cut: the last turn/end
// plus the standalone events after it, stopping before the next turn/start,
// an appended user message, or an inbox splice. ok=false when no turn has
// completed.
func LatestCompletedPrefixBoundary(events []Event) (int64, bool) {
	last := -1
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "turn/end" {
			last = i
			break
		}
	}
	if last < 0 {
		return 0, false
	}
	boundary := events[last].Seq
	for _, ev := range events[last+1:] {
		if ev.Type == "turn/start" || (ev.Type == "user/message" && ev.SurfaceOp.Append) || ev.Type == "agent/inbox/spliced" {
			break
		}
		boundary = ev.Seq
	}
	return boundary, true
}

// BuildForkSeed copies the inclusive prefix through boundary, marks the
// inherited cut with session/end-seed, and closes an open tail turn with
// forked results and step/turn endings (dsh buildForkSeed). The inherited
// event count for the child header is boundary+1: the marker and closers
// are the child's own events.
func BuildForkSeed(events []Event, boundary int64) []Event {
	prefix := append([]Event(nil), events[:boundary+1]...)
	prefix = append(prefix, Event{
		Seq:  boundary + 1,
		Time: events[boundary].Time,
		Type: "session/end-seed",
		Data: toValue(map[string]any{"inherited": true}),
	})
	return append(prefix, openTurnClosers(prefix, "forked")...)
}

// InterruptedTurnClosers balances a log whose tail turn was interrupted
// (the process died mid-turn): error results for its unanswered tool
// calls, then step/end and turn/end {reason:{kind:"interrupted"}} (dsh
// repair.ts interruptedTurnClosers). A balanced log returns none.
func InterruptedTurnClosers(events []Event) []Event {
	return openTurnClosers(events, "interrupted")
}

// CloseInterruptedTurn appends InterruptedTurnClosers to the log. dsh
// runs it when an agent takes write ownership of a persisted session:
// without it the next request carries tool calls without results, which
// providers reject, and every later turn fails. It returns how many
// events it appended.
func (s *Session) CloseInterruptedTurn() (int, error) {
	closers := InterruptedTurnClosers(s.Events())
	for _, ev := range closers {
		if _, err := s.appendChecked(ev.Type, ev.Data, ev.SurfaceOp, ev.SourceEventSeqs); err != nil {
			return 0, err
		}
	}
	return len(closers), nil
}

type pendingCall struct {
	callID  string
	step    int64
	callSeq *int64
}

func eventMap(ev Event) map[string]any {
	m, _ := ev.Data.(map[string]any)
	return m
}

func eventInt(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case interface{ Int64() (int64, error) }:
		n, _ := v.Int64()
		return n
	}
	return 0
}

// openTurnClosers is dsh openTurnClosers(events, {kind: cause}) for cause
// "forked" or "interrupted": unmatched calls of the open step get error
// results, then step/end and a turn/end {reason:{kind: cause}}. A balanced
// log returns none.
func openTurnClosers(events []Event, cause string) []Event {
	openTurn, openStep := int64(-1), int64(-1)
	var pending []*pendingCall
	byID := map[string]*pendingCall{}
	reset := func() {
		pending = nil
		byID = map[string]*pendingCall{}
	}
	for _, ev := range events {
		m := eventMap(ev)
		switch ev.Type {
		case "turn/start":
			openTurn, openStep = eventInt(m, "turn"), -1
			reset()
		case "turn/end":
			openTurn, openStep = -1, -1
			reset()
		case "step/start":
			openStep = eventInt(m, "step")
		case "step/end":
			openStep = -1
			reset()
		case "assistant/message":
			msg, _ := m["message"].(map[string]any)
			blocks, _ := msg["content"].([]any)
			for _, raw := range blocks {
				b, _ := raw.(map[string]any)
				if b["type"] != "tool-call" {
					continue
				}
				id, _ := b["id"].(string)
				if id == "" {
					continue
				}
				pc := &pendingCall{callID: id, step: eventInt(m, "step")}
				pending = append(pending, pc)
				byID[id] = pc
			}
		case "tool/call":
			id, _ := m["callId"].(string)
			if pc := byID[id]; pc != nil {
				seq := ev.Seq
				pc.callSeq = &seq
			}
		case "tool/result":
			msg, _ := m["message"].(map[string]any)
			src, _ := msg["source"].(map[string]any)
			id, _ := src["callId"].(string)
			if id == "" {
				id, _ = m["callId"].(string)
			}
			if pc := byID[id]; pc != nil {
				delete(byID, id)
				for i, p := range pending {
					if p == pc {
						pending = append(pending[:i], pending[i+1:]...)
						break
					}
				}
			}
		}
	}
	if openTurn < 0 || len(events) == 0 {
		return nil
	}
	last := events[len(events)-1]
	seq, t := last.Seq+1, last.Time
	var closers []Event
	for _, pc := range pending {
		started := pc.callSeq != nil
		startedText, notStartedText := forkedCallStartedText, forkedCallNotStartedText
		if cause == "interrupted" {
			startedText, notStartedText = interruptedCallStartedText, interruptedCallNotStartedText
		}
		text, errName, errCode := notStartedText, "ToolNotStartedError", ToolNotStartedCode
		if started {
			text, errName, errCode = startedText, "ToolOutcomeUnknownError", ToolOutcomeUnknownCode
		}
		msg := map[string]any{
			"id":         fmt.Sprintf("%s-tool-result-%s-%d", cause, pc.callID, seq),
			"role":       "tool",
			"toolCallId": pc.callID,
			"isError":    true,
			"source":     map[string]any{"kind": "tool", "callId": pc.callID},
			"content":    []any{map[string]any{"type": "text", "text": text}},
		}
		ev := Event{
			Seq: seq, Time: t, Type: "tool/result",
			Data:      toValue(map[string]any{"turn": openTurn, "step": pc.step, "message": msg, "error": map[string]any{"name": errName, "code": errCode}}),
			SurfaceOp: SurfaceOp{Append: true},
		}
		if started {
			ev.SourceEventSeqs = []int64{*pc.callSeq}
		}
		closers = append(closers, ev)
		seq++
	}
	if openStep >= 0 {
		closers = append(closers, Event{Seq: seq, Time: t, Type: "step/end", Data: toValue(map[string]any{"turn": openTurn, "step": openStep})})
		seq++
	}
	closers = append(closers, Event{Seq: seq, Time: t, Type: "turn/end", Data: toValue(map[string]any{"turn": openTurn, "reason": map[string]any{"kind": cause}})})
	return closers
}
