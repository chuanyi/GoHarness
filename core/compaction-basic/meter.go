package compactionbasic

// Token estimation for compaction pricing. dsh consumes the separate
// token-meter service (fixed heuristic estimator); the Go port folds the
// same estimator into this package — the service seam can be split out
// later without changing the vocabulary.

import (
	"unicode/utf8"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// measurement is the unified pressure and surface measurement (dsh
// TokenMeasurement subset).
type measurement struct {
	// nodes prices the current surface in order.
	nodes []pricedNode
	// total is the sum over nodes.
	total int
}

type pricedNode struct {
	seq    int64
	tokens int
}

// estimateText prices one text payload with the fixed estimator
// (characters/4, minimum 1 for non-empty).
func estimateText(s string) int {
	n := utf8.RuneCountInString(s)
	if n == 0 {
		return 0
	}
	if n < 4 {
		return 1
	}
	return n / 4
}

// estimateMessage prices one message over its content blocks.
func estimateMessage(msg llm.Message) int {
	total := 0
	for _, b := range msg.Content {
		switch b.Type {
		case llm.BlockText:
			total += estimateText(b.Text)
		case llm.BlockToolCall:
			total += estimateText(b.CallName) + estimateText(b.Arguments) + 4
		case llm.BlockToolResult:
			for _, inner := range b.Content {
				total += estimateText(inner.Text)
			}
		}
	}
	return total
}

// measure prices the current surface: one entry per surface node in order
// (dsh token-meter measure; the fold replay).
func measure(sess *session.Session) measurement {
	events := sess.Events()
	nodes := sess.SurfaceNodes()
	m := measurement{nodes: make([]pricedNode, 0, len(nodes))}
	for _, seq := range nodes {
		if seq < 0 || seq >= int64(len(events)) {
			continue
		}
		tokens := 0
		if msg, ok := deriveMessage(events[seq]); ok {
			tokens = estimateMessage(msg)
		}
		m.nodes = append(m.nodes, pricedNode{seq: seq, tokens: tokens})
		m.total += tokens
	}
	return m
}

// deriveMessage projects one surface event to its message (dsh
// deriveEventMessage; nil for empty assistant/message).
func deriveMessage(ev session.Event) (llm.Message, bool) {
	switch ev.Type {
	case "user/message":
		var msg llm.Message
		if decodeEvent(ev, &msg) {
			return msg, true
		}
	case "assistant/message":
		var payload struct {
			Message llm.Message `json:"message"`
		}
		if decodeEvent(ev, &payload) {
			if len(payload.Message.Content) == 0 {
				return llm.Message{}, false
			}
			return payload.Message, true
		}
	case "tool/result":
		var res struct {
			Message llm.Message `json:"message"`
		}
		if decodeEvent(ev, &res) && res.Message.ID != "" {
			return res.Message, true
		}
	}
	return llm.Message{}, false
}
