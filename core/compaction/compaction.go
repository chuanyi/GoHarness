// Package compaction is the Go port of @deepseek-ai/dsh-compaction (Service
// Definition): the ctx service "compaction" — history compaction that
// replaces an older surface span with one summary checkpoint node.
//
// Providers implement the Engine interface (compaction-basic is the default
// backend); the vocabulary — `compaction/start`、`compaction/summary`、
// `compaction/end` session events, the replace surfaceOp with
// sourceEventSeqs provenance, and CompactionResult — matches dsh exactly so
// the durable log is dual-runnable.
package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// marshalData renders event data to JSON bytes (losslessly).
func marshalData(ev session.Event) ([]byte, error) {
	return losslessjson.Marshal(ev.Data)
}

// jsonUnmarshal decodes lossless JSON into v.
func jsonUnmarshal(raw []byte, v any) error {
	return json.Unmarshal(raw, v)
}

// CompactionID is one compaction transaction's stable identity (dsh
// CompactionId; UUIDv4 string).
type CompactionID = string

// Trigger asks a backend to consider compaction (dsh CompactionTrigger).
type Trigger = string

// Triggers.
const (
	TriggerPressure        = "pressure"
	TriggerContextOverflow = "context-overflow"
)

// ManualCompactionErrorCode is the closed failure-class union (dsh
// ManualCompactionErrorCode).
type ManualCompactionErrorCode = string

// Manual failure classes.
const (
	CodeBusy        ManualCompactionErrorCode = "busy"
	CodeCancelled   ManualCompactionErrorCode = "cancelled" //nolint:misspell // wire enum
	CodeChanged     ManualCompactionErrorCode = "changed"
	CodeSummary     ManualCompactionErrorCode = "summary"
	CodeCommit      ManualCompactionErrorCode = "commit"
	CodePersistence ManualCompactionErrorCode = "persistence"
)

// ManualCompactionError classifies an expected manual-compaction failure
// (dsh ManualCompactionError).
type ManualCompactionError struct {
	Code ManualCompactionErrorCode
	Err  error
}

func (e *ManualCompactionError) Error() string {
	return fmt.Sprintf("manual compaction: %s: %v", e.Code, e.Err)
}
func (e *ManualCompactionError) Unwrap() error { return e.Err }

// Result is one successful compaction's durable record (dsh
// CompactionResult).
type Result struct {
	CompactionID    CompactionID
	SourceCommandID string // manual command, when present
	StartSeq        int64  // compaction/start
	SummarySeq      int64  // compaction/summary
	EndSeq          int64  // compaction/end
	Summary         []llm.ContentBlock
	ShadowedRange   struct {
		Start int64 // surface-position span: first shadowed node's seq
		End   int64 // last shadowed node's seq (may be < Start after prior replaces)
	}
	ShadowedSeqs       []int64
	ShadowedTokenCount int
}

// Engine is the compaction service interface (dsh CompactionEngine
// abstract class; compaction-basic provides the default implementation).
type Engine interface {
	// AutoEnabled gates the agent loop's between-step pressure check
	// (config auto).
	AutoEnabled() bool
	// CompactIfNeeded considers automatic compaction for one trigger; a nil
	// result means no compaction ran.
	CompactIfNeeded(agent agent.Agent, trigger Trigger, signal context.Context) (*Result, error)
	// CompactNow forces one useful compaction on an idle agent; nil means no
	// safe useful range exists.
	CompactNow(agent agent.Agent, signal context.Context, sourceCommandID string) (*Result, error)
	// CompactRegion forcibly compacts an inclusive surface-position span.
	CompactRegion(start, end int64, agent agent.Agent, signal context.Context) (*Result, error)
}

// CheckpointSource builds the replacement message's provenance (dsh
// compactCheckpointSource: kind=plugin, plugin=compact).
func CheckpointSource(compactionID, sourceCommandID string) llm.Source {
	src := llm.Source{Kind: llm.SourcePlugin, Plugin: "compact", CompactionID: compactionID}
	if sourceCommandID != "" {
		src.SourceCommandID = sourceCommandID
	}
	return src
}

// IsCheckpointSource tests persisted message provenance (dsh
// isCompactCheckpointSource).
func IsCheckpointSource(src llm.Source) bool {
	return src.Kind == llm.SourcePlugin && src.Plugin == "compact"
}

// pairingState is the incremental tool-pairing balance for one session
// surface (dsh tool-pairing BalanceCache).
type pairingState struct {
	generation         int
	cutBalanced        []bool // cut i = balanced after processing i nodes
	indexBySeq         map[int64]int
	inProgressToolCall int
}

// eventDelta returns how one surface event changes the in-progress
// tool-call count (dsh eventDelta).
func eventDelta(ev session.Event) int {
	switch ev.Type {
	case "assistant/message":
		var payload struct {
			Message llm.Message `json:"message"`
		}
		raw, err := marshalData(ev)
		if err != nil {
			return 0
		}
		if err := jsonUnmarshal(raw, &payload); err != nil {
			return 0
		}
		n := 0
		for _, b := range payload.Message.Content {
			if b.Type == llm.BlockToolCall {
				n++
			}
		}
		return n
	case "tool/result":
		return -1
	default:
		return 0
	}
}

// extendCache folds not-yet-processed surface nodes into the balance state
// (dsh extendCache; throws on a tool/result without an open call).
func (p *pairingState) extend(events []session.Event, seqs []int64) error {
	processed := len(p.cutBalanced) - 1
	tail := seqs[processed:]
	inProgress := p.inProgressToolCall
	pending := make([]bool, 0, len(tail))
	for _, seq := range tail {
		if seq < 0 || seq >= int64(len(events)) || events[seq].Seq != seq {
			return fmt.Errorf("tool-pairing balance: surface seq %d has no matching session event (corrupt surface)", seq)
		}
		inProgress += eventDelta(events[seq])
		if inProgress < 0 {
			return fmt.Errorf("tool-pairing balance: tool/result at surface seq %d has no matching tool-call (corrupt surface)", seq)
		}
		pending = append(pending, inProgress == 0)
	}
	for i, seq := range tail {
		p.indexBySeq[seq] = processed + i
	}
	p.cutBalanced = append(p.cutBalanced, pending...)
	p.inProgressToolCall = inProgress
	return nil
}

// pairingCache tracks balance state per session (dsh WeakMap; a plain map
// is fine for the Go port — sessions are disposed explicitly).
var pairingMu sync.Mutex
var pairingCache = map[*session.Session]*pairingState{}

// balanceStateOf returns the pairing state synchronized with the current
// session surface.
func balanceStateOf(sess *session.Session) (*pairingState, error) {
	seqs := sess.SurfaceNodes()
	generation := sess.ReplaceGeneration()
	pairingMu.Lock()
	defer pairingMu.Unlock()
	p, ok := pairingCache[sess]
	if !ok || p.generation != generation || len(p.cutBalanced)-1 > len(seqs) {
		rebuilt := &pairingState{generation: generation, cutBalanced: []bool{true}, indexBySeq: map[int64]int{}}
		if err := rebuilt.extend(sess.Events(), seqs); err != nil {
			return nil, err
		}
		pairingCache[sess] = rebuilt
		return rebuilt, nil
	}
	if len(p.cutBalanced)-1 < len(seqs) {
		if err := p.extend(sess.Events(), seqs); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func cutBalance(p *pairingState, seq int64, offset int) (bool, error) {
	idx, ok := p.indexBySeq[seq]
	if !ok {
		return false, fmt.Errorf("tool-pairing balance: surface seq %d not found", seq)
	}
	return p.cutBalanced[idx+offset], nil
}

// ToolPairingBalancedBefore reports whether the cut immediately before a
// surface node is pairing-balanced (dsh toolPairingBalancedBefore).
func ToolPairingBalancedBefore(sess *session.Session, seq int64) (bool, error) {
	p, err := balanceStateOf(sess)
	if err != nil {
		return false, err
	}
	return cutBalance(p, seq, 0)
}

// ToolPairingBalancedAfter reports whether the cut immediately after a
// surface node is pairing-balanced (dsh toolPairingBalancedAfter).
func ToolPairingBalancedAfter(sess *session.Session, seq int64) (bool, error) {
	p, err := balanceStateOf(sess)
	if err != nil {
		return false, err
	}
	return cutBalance(p, seq, 1)
}

// RequestHeader resolves the latest durable routed request's config (dsh
// Session.requestHeader).
func RequestHeader(sess *session.Session) (system string, tools []llm.ToolSchema, provider, model string, ok bool) {
	events := sess.Events()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "request/header" {
			continue
		}
		var payload struct {
			Header struct {
				Config struct {
					Provider string `json:"provider"`
					Model    string `json:"model"`
				} `json:"config"`
				System string           `json:"system"`
				Tools  []llm.ToolSchema `json:"tools"`
			} `json:"header"`
		}
		raw, err := marshalData(events[i])
		if err != nil {
			continue
		}
		if err := jsonUnmarshal(raw, &payload); err != nil {
			continue
		}
		return payload.Header.System, payload.Header.Tools, payload.Header.Config.Provider, payload.Header.Config.Model, true
	}
	return "", nil, "", "", false
}

// SummaryInstruction is the dsh COMPACTION_INSTRUCTION (the directive the
// summarizer appends as the final user message).
var SummaryInstruction = strings.TrimSpace(`
You are now acting as a compaction engine for this AI coding assistant. Condense the conversation ABOVE into a structured checkpoint that lets another model resume the work with no loss of essential context.

Output EXACTLY the Markdown structure below: keep every section, in order. Use terse bullets, not prose paragraphs. Write "(none)" for an empty section — never drop a section.

## Primary Request and Intent
- [the user's original and evolving goals; quote verbatim where the exact wording matters]

## Key Technical Concepts
- [technologies, frameworks, patterns, and conventions in play]

## Files and Code
- [exact path: why it matters, key changes or snippets]

## Errors and Fixes
- [error: how it was resolved, plus any related user feedback]

## Pending Jobs
- [explicitly requested work not yet completed]

## Current Work
- [precisely what was in progress at this checkpoint]

## Next Step
- [the single next action, directly in line with the most recent request, or "(none)"]

## Critical Context
- [decisions and their rationale, constraints, user preferences, open questions, data needed to continue]

Rules:
- Write concise English engineering prose. Preserve exact file paths, commands, error strings, identifiers, numeric values, function signatures, and syntax fragments.
- Capture user feedback and explicit instructions faithfully, especially corrections.
- Do NOT mention this summarization request or that the context was compacted.
- Output only the checkpoint text: do not call any tool or take any other action.
- If the conversation already contains a <compacted-summary> block, it is a PRIOR checkpoint. Do not copy it forward verbatim: preserve still-true facts, drop stale ones, and merge newer information into a single consolidated summary under the same structure.
`)

// CheckpointPreamble frames the replacement message as established context
// (dsh CHECKPOINT_PREAMBLE).
const CheckpointPreamble = "This is an automatically generated checkpoint condensing an earlier span of the conversation to free up context. Treat the captured context as established background and build on it without restating it. Continue the task directly from the messages that follow, without acknowledging this checkpoint."

const summaryOpenTag = "<compacted-summary>"
const summaryCloseTag = "</compacted-summary>"

// FrameSummary wraps raw summary blocks in the durable checkpoint framing
// (dsh frameSummary).
func FrameSummary(summary []llm.ContentBlock) []llm.ContentBlock {
	out := make([]llm.ContentBlock, 0, len(summary)+2)
	out = append(out, llm.NewTextBlock(CheckpointPreamble+"\n\n"+summaryOpenTag))
	out = append(out, summary...)
	out = append(out, llm.NewTextBlock(summaryCloseTag))
	return out
}

// SummaryText keeps only text blocks and rejects image output (dsh
// summaryText).
func SummaryText(blocks []llm.ContentBlock) ([]llm.ContentBlock, error) {
	out := make([]llm.ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			return nil, fmt.Errorf("compaction summary cannot contain image output")
		}
		if b.Type == llm.BlockText {
			out = append(out, b)
		}
	}
	return out, nil
}

// 服务由 compaction-basic 提供（本包是 Service Definition，无插件注册）。
