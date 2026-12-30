package systemprompt

import (
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// SystemPromptCommit is one uncommitted system-prompt surface operation
// (dsh SystemPromptCommit). The agent-loop applies the commits in order,
// each through Session.AppendSurface with the carried intent.
//
// Today two intents are produced:
//
//   - Append (surfaceOp:"append") — first prompt for this session
//   - Replace (surfaceOp:replace a single surviving system node) — every
//     later transition (plan-mode enter / exit, prompt section additions,
//     tool catalog changes that need a fresh prefix, etc.)
//
// Dormant empty tails (cleared non-head nodes) are kept as "replace to
// empty string" so the fold can re-expand them on the next non-empty
// render. They are required by dsh `systemNodes.slice(1).filter(text
// !== "").map(replace(""))` (dsh uses single-quoted empty strings).
type SystemPromptCommit struct {
	Message   llm.Message
	SurfaceOp session.SurfaceOp
	// Sources lists every shadowed surface node when SurfaceOp.Replace
	// is set; Session.AppendSurface validates that this matches the
	// shadowed range before admitting the event (dsh
	// assertProvenance).
	Sources []int64
}

// Append returns a SystemPromptCommit that appends a fresh head node.
func Append(msg llm.Message) SystemPromptCommit {
	return SystemPromptCommit{Message: msg, SurfaceOp: session.SurfaceOp{Append: true}}
}

// Replace returns a SystemPromptCommit that replaces one surviving
// surface node in-place (head, or a non-head tail when series break).
func Replace(msg llm.Message, seq int64) SystemPromptCommit {
	return SystemPromptCommit{
		Message:   msg,
		SurfaceOp: session.SurfaceOp{Replace: true, Start: seq, End: seq},
		Sources:   []int64{seq},
	}
}

// SystemPromptDecisionInput is the request-series facts one prompt
// decision is made under (dsh SystemPromptDecisionInput).
type SystemPromptDecisionInput struct {
	// InHistory reports whether the prepared route for this attempt
	// reads a later `system` message as the effective prompt. go-harness
	// does not yet model the LLM provider's in-history reads (Phase 2
	// work), so callers always pass false and the projection treats
	// every render as a "current head" update.
	InHistory bool
	// StartsSeries reports whether this step's request starts a new
	// model-message series. dsh sets true when a pre-step listener
	// declared one, the surface was replaced since the last request, or
	// the assembled tool schemas differ from the logged header. Today
	// go-harness doesn't compute any of these from the agent-loop
	// because Bug B's full scope (requestSurfaceGeneration +
	// toolsChanged plumbing) is the next iteration; passing false is
	// safe — it just means the projection only reacts to actual
	// text changes instead of forcing a series break on tool changes.
	StartsSeries bool
}

// SystemPromptProjection decides how a rendered system prompt reaches
// the surface without owning the commit. Mirrors dsh
// `packages/core/agent-loop/src/runtime-context.ts:60-106`.
//
// State machine:
//
//	no head node              → Append (one head with the rendered text)
//	head text == rendered     → noop (no event written)
//	head text != rendered     → Replace(head.seq) with new rendered text
//
// The first prompt, even empty, reserves surface node 0 — dsh invariant
// that the canonical system-message fold always has a head to anchor
// replacements. An empty render replaces the head with an empty
// text block (dormant), so a later non-empty render can replace it
// back. We do not implement the "clear later non-empty tails" path
// because go-harness never appends more than one system node today
// (Bug B's first iteration is one-node dedup + replace).
type SystemPromptProjection struct{}

// NewSystemPromptProjection returns the system-prompt projection. Its
// messages carry the dsh 0.1.7 V4 provenance {kind: 'system-prompt'}.
func NewSystemPromptProjection() *SystemPromptProjection {
	return &SystemPromptProjection{}
}

// systemNode is one surviving system/message surface node.
type systemNode struct {
	Seq  int64
	Text string // "" when the head is dormant
}

// systemNodes scans the session's surface fold for system/message
// nodes, in surface order, returning each seq together with its
// current rendered text (or "" when the head was cleared).
func (p *SystemPromptProjection) systemNodes(sess *session.Session) []systemNode {
	nodes := make([]systemNode, 0)
	seqs := sess.SurfaceNodes()
	if len(seqs) == 0 {
		return nodes
	}
	events := sess.Events()
	for _, seq := range seqs {
		if seq < 0 || int(seq) >= len(events) {
			continue
		}
		ev := events[seq]
		if ev.Type != "system/message" {
			continue
		}
		nodes = append(nodes, systemNode{Seq: seq, Text: systemMessageText(ev)})
	}
	return nodes
}

// systemMessageText reads the rendered text out of a system/message
// event (dsh `textOf` helper, packages/core/agent-loop/src/runtime-
// context.ts:21-24). The event's Data round-trips through losslessjson
// (see Session.appendChecked) so a pre-Append llm.Message becomes a
// generic map[string]any tree by the time it's in Events(); we walk
// the map directly rather than asserting on llm.Message.
func systemMessageText(ev session.Event) string {
	m, ok := ev.Data.(map[string]any)
	if !ok {
		return ""
	}
	raw, ok := m["message"].(map[string]any)
	if !ok {
		return ""
	}
	content, ok := raw["content"].([]any)
	if !ok {
		return ""
	}
	for _, c := range content {
		block, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if block["type"] == "text" {
			if s, ok := block["text"].(string); ok {
				return s
			}
		}
	}
	return ""
}

// newSystemMessage builds the canonical system-message wire shape the
// fold expects (mirrors dsh `createSystemMessage`).
func (p *SystemPromptProjection) newSystemMessage(text string) llm.Message {
	return llm.NewMessage(
		llm.RoleSystem,
		[]llm.ContentBlock{llm.NewTextBlock(text)},
		llm.Source{Kind: llm.SourceSystemPrompt},
	)
}

// Project returns the ordered list of commits that bring the session's
// system-message surface into agreement with the rendered prompt and
// the request-series input. An empty list means no event is needed
// (the head already carries the rendered text).
//
// Mirrors dsh `SystemPromptProjection.project`:
//   - no head           → Append(head with rendered)
//   - head text == rendered → []
//   - head text != rendered → Replace(head) with new text
func (p *SystemPromptProjection) Project(sess *session.Session, rendered string, input SystemPromptDecisionInput) []SystemPromptCommit {
	nodes := p.systemNodes(sess)
	if len(nodes) == 0 {
		// First prompt for this session — even empty reserves the head.
		return []SystemPromptCommit{Append(p.newSystemMessage(rendered))}
	}
	head := nodes[0]
	// dsh parity: when inHistory is false (every go-harness call today),
	// the projection treats every render as a current-head update — a
	// series break, a rendered=="" clear, or a same-text noop falls
	// out of the same head-vs-rendered comparison.
	_ = input
	if head.Text == rendered {
		return nil
	}
	return []SystemPromptCommit{Replace(p.newSystemMessage(rendered), head.Seq)}
}
