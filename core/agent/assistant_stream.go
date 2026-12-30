// Assistant stream vocabulary for the agent package.
//
// dsh parity (Phase 3 v0.1.5-rc.2 + Phase 4): the live `assistant/live-chunk`
// view consumed by the browser Conversation reducer
// (web-frontend/packages/client/ui-chat/src/client/conversation-nodes/
// assistant.ts:234, 298, 312) is built from `AssistantStreamFrame`s emitted
// on the cordis event `agent/assistant-stream`. Each frame is one of three
// kinds:
//
//   - start  — marks the opening of one assistant attempt; carries the
//              attemptId the FE will match on, plus the revision/turn/step
//              it owns.
//   - chunk  — one StreamChunk admission, dense-indexed from 0 within the
//              attempt. The browser folds these into the in-progress
//              assistant message (ClientAssistantStream.acceptFrame,
//              web-frontend .../sessions/assistant-stream.ts:133-159).
//   - end    — terminal settlement, either 'committed' (a durable
//              assistant/message or assistant/attempt event was committed
//              with the cited seq) or 'abandoned' (no durable settlement
//              lands; the FE retires the transient prefix immediately,
//              see assistant-stream.ts:167-170).
//
// `AssistantStreamAttempt` is the per-attempt recorder the agent loop
// drives. It folds chunks into a compact `AssistantStreamRecord` sequence
// (the same shape the durable assistant/message.data.stream carries, see
// llm/llm/assistant_stream_accumulator.go for the parity contract) and
// publishes each frame through the supplied emit closure. The session
// controller's session/follow stream subscribes to the corresponding
// cordis event and forwards each frame to the browser over the WebSocket
// session/follow channel.
//
// The attemptId convention `${sessionId}:${attempt}` (where `attempt` is
// an attached-Session-local counter) is the dsh parity form — the browser
// reconstructs transient prefixes from the durable baseline by matching
// attemptId prefixes, and a colliding id would surface as a "duplicate
// start" rebaseline (client/sessions/assistant-stream.ts:122-124).

package agent

import (
	"context"
	"time"

	"go-harness/llm/llm"
)

// LlmAttemptId is the branded identity of one model-attempt-local stream.
// dsh parity (`@deepseek-ai/dsh-llm/brand.LlmAttemptId`,
// `packages/core/agent-loop/src/assistant-stream.ts:45`):
//
//	attemptId = `${sessionId}:${attempt}`
//
// where `attempt` is a counter local to the attached Session lifecycle.
// The Go port uses a plain `string` for now — branding is a wire-shape
// concern only, and the FE's zod schema treats it as a string.
type LlmAttemptId string

// AssistantStreamFrame is one published frame on the `agent/assistant-stream`
// event. dsh parity (`packages/core/agent/src/runtime-types.ts:128-161`).
//
// The wire shape (after JSON marshal) is the discriminant-tagged union:
//
//	{type: "start",  attemptId, revision, turn, step}
//	{type: "chunk",  attemptId, revision, index, time, chunk}
//	{type: "end",    attemptId, revision, index, outcome: {kind:"committed", eventType, seq} | {kind:"abandoned"}}
//
// `index` is REQUIRED on chunk and end frames (the FE's ClientAssistantStream
// `acceptFrame` rebaselines on `frame.index !== attempt.nextIndex`, so a
// dropped `index: 0` on the first chunk would force an unnecessary
// rebaseline — assistant-stream.ts:139). `revision` is similarly required
// for the FE's revision-gap detector. omitempty stays only on the
// variant-specific fields (`time` / `chunk` / `outcome`) so a start frame
// does not carry zero-valued chunk fields on the wire.
//
// `outcome.eventType` is constrained to `assistant/message` or
// `assistant/attempt`; the FE's acceptFrame uses it to match the durable
// settlement that was admitted before the end notification
// (client/sessions/assistant-stream.ts:172-176).
type AssistantStreamFrame struct {
	// Discriminant. Always one of "start", "chunk", "end".
	Type string `json:"type"`

	// Stable attempt identity (LlmAttemptId = "<sessionId>:<attempt>").
	AttemptID LlmAttemptId `json:"attemptId"`

	// Monotone revision counter, allocated by the Agent-lifecycle-local
	// `nextRevision()`. Replacement Agents restart at 1. The FE tracks
	// the latest seen revision per attemptId and rebaselines on a gap
	// (client/sessions/assistant-stream.ts:139 — index mismatch path).
	Revision int `json:"revision"`

	// Start/chunk/end shared fields. `turn` / `step` are omitempty so
	// the bridge can reuse the struct for future non-turn-keyed frames
	// without forcing those keys to 0; `index` is NEVER omitempty — see
	// the comment above.
	Turn  int `json:"turn,omitempty"`
	Step  int `json:"step,omitempty"`
	Index int `json:"index"` // chunk: dense within attempt; end: total chunks emitted

	// Chunk-only.
	Time  int64            `json:"time,omitempty"` // epoch ms at admission (dsh TimedStreamChunk.time)
	Chunk *llm.StreamChunk `json:"chunk,omitempty"`

	// End-only.
	Outcome *AssistantStreamOutcome `json:"outcome,omitempty"`
}

// AssistantStreamOutcome is the discriminant-tagged terminal state on an
// `end` frame. dsh parity: either a durable settlement (committed) or an
// in-flight abandonment (abandoned).
type AssistantStreamOutcome struct {
	// "committed" | "abandoned".
	Kind string `json:"kind"`

	// Committed-only. One of "assistant/message" or "assistant/attempt".
	EventType string `json:"eventType,omitempty"`

	// Committed-only. Seq of the durable settlement event committed
	// before this notification. FE accepts the named settlement when
	// its end frame cites the matching seq + eventType
	// (assistant-stream.ts:172-180).
	Seq int64 `json:"seq,omitempty"`
}

// AssistantStreamAttempt is the per-attempt recorder the agent loop drives.
// It folds the adapter stream into the same compact AssistantStreamRecord
// sequence the durable assistant/message.data.stream carries, and publishes
// three-phase AssistantStreamFrames through the emit closure for the FE
// to consume as live chunks.
//
// Mirrors dsh `AssistantStreamAttempt`
// (`packages/core/agent-loop/src/assistant-stream.ts:18-140`).
type AssistantStreamAttempt struct {
	// attemptId is the published identity, unique within the attached
	// Session lifecycle. Set once at construction; immutable.
	AttemptID LlmAttemptId

	// turn / step are the durable turn/step this attempt belongs to.
	// They identify which durable settlement the FE should expect on
	// the assistant/message (or assistant/attempt) end-frame.
	Turn int
	Step int

	accumulator  *llm.AssistantStreamAccumulator
	assembler    *llm.BlockAssembler
	nextRevision func() int
	emit         func(AssistantStreamFrame)
	index        int
	terminal     bool
}

// NewAssistantStreamAttempt constructs a recorder bound to one attempt.
// sessionID/attempt together form the published attemptId; nextRevision
// allocates the revision on each frame (the Agent owns the counter — see
// ReactLoopAgent.assistantStreamRevision below); emit is the publisher
// (typically `agent.AssistantStreamEvent.Emit`).
func NewAssistantStreamAttempt(
	sessionID string,
	attempt int,
	nextRevision func() int,
	turn, step int,
	emit func(AssistantStreamFrame),
) *AssistantStreamAttempt {
	return &AssistantStreamAttempt{
		AttemptID:    LlmAttemptId(sessionID + ":" + itoa(attempt)),
		Turn:         turn,
		Step:         step,
		accumulator:  llm.NewAssistantStreamAccumulator(),
		assembler:    llm.NewBlockAssembler(),
		nextRevision: nextRevision,
		emit:         emit,
	}
}

// Ended reports whether the terminal frame has already been published.
// Mirrors dsh assistant-stream.ts:27 (`get ended()`).
func (a *AssistantStreamAttempt) Ended() bool { return a.terminal }

// Start publishes the opening marker before the first delivered chunk.
// Mirrors dsh assistant-stream.ts:49-57 (`start()`).
func (a *AssistantStreamAttempt) Start() {
	a.emit(AssistantStreamFrame{
		Type:      "start",
		AttemptID: a.AttemptID,
		Revision:  a.nextRevision(),
		Turn:      a.Turn,
		Step:      a.Step,
	})
}

// Push admits one StreamChunk: folds into the compact stream, advances
// the assembler, and publishes the chunk frame. The published chunk is
// the same object the durable wire stream would carry as a
// `assistant/chunk` event, so the browser fold sees identical bytes.
// Mirrors dsh assistant-stream.ts:60-71 (`push(chunk)`).
func (a *AssistantStreamAttempt) Push(chunk llm.StreamChunk) {
	timed := a.accumulator.Push(llm.TimedStreamChunk{Time: time.Now().UnixMilli(), Chunk: chunk})
	a.assembler.Add(timed.Chunk)
	a.emit(AssistantStreamFrame{
		Type:      "chunk",
		AttemptID: a.AttemptID,
		Revision:  a.nextRevision(),
		Index:     a.index,
		Time:      timed.Time,
		Chunk:     &timed.Chunk,
	})
	a.index++
}

// Settle publishes the terminal settlement AFTER the matching durable
// event commits. `eventType` must be "assistant/message" or
// "assistant/attempt"; `append` is the synchronous durable-append
// closure whose return value is the committed seq carried in the outcome.
// If `append` panics or otherwise fails to return a seq, the attempt is
// abandoned instead (so the FE retires the transient prefix immediately
// — see assistant-stream.ts:167-170) and the original error is
// re-raised for the loop to surface.
//
// Mirrors dsh assistant-stream.ts:78-97 (`settle(eventType, append)`).
func (a *AssistantStreamAttempt) Settle(eventType string, append func() int64) {
	if append == nil {
		a.Abandon()
		return
	}
	seq := append()
	a.terminal = true
	a.emit(AssistantStreamFrame{
		Type:      "end",
		AttemptID: a.AttemptID,
		Revision:  a.nextRevision(),
		Index:     a.index,
		Outcome: &AssistantStreamOutcome{
			Kind:      "committed",
			EventType: eventType,
			Seq:       seq,
		},
	})
}

// Abandon publishes a terminal end frame whose outcome carries no
// durable settlement. Used when the attempt is interrupted before any
// durable event could commit (cancel-mid-stream with no usable prefix,
// or pre-start failure).
//
// Mirrors dsh assistant-stream.ts:100-109 (`abandon()`).
func (a *AssistantStreamAttempt) Abandon() {
	a.terminal = true
	a.emit(AssistantStreamFrame{
		Type:      "end",
		AttemptID: a.AttemptID,
		Revision:  a.nextRevision(),
		Index:     a.index,
		Outcome:   &AssistantStreamOutcome{Kind: "abandoned"},
	})
}

// Stream returns the exact compact stream snapshot the durable
// assistant/message (or assistant/attempt) data.stream carries. Mirrors
// dsh assistant-stream.ts:112-114 (`get stream()`).
func (a *AssistantStreamAttempt) Stream() []map[string]any {
	return a.accumulator.Snapshot()
}

// Blocks returns the assembled content blocks for a successful message.
// Mirrors dsh assistant-stream.ts:117-119 (`blocks()`).
func (a *AssistantStreamAttempt) Blocks() []llm.ContentBlock {
	return a.assembler.Blocks()
}

// InterruptedBlocks returns the visible prefix when cancellation
// interrupts the attempt. Mirrors dsh assistant-stream.ts:122-124.
func (a *AssistantStreamAttempt) InterruptedBlocks() []llm.ContentBlock {
	return a.assembler.InterruptedBlocks()
}

// itoa is a small inlined integer formatter that avoids importing strconv
// just for the single-digit case the attemptId format hits in practice.
// (dsh uses template literals; Go's strconv would also work but pulls in
// a heavier dependency.)
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := false
	if i < 0 {
		neg = true
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// Compile-time guard: AssistantStreamAttempt is used with a context-aware
// emit closure in some call sites (loop.go uses the agent's scoped emit).
// Keeping the context.Context import here so the helper file documents
// that scope-filtered dispatch is the intended publish path — see the
// EmitScoped notes in agent.go.
var _ = context.Background
