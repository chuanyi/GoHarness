package llm

import (
	"encoding/json"
	"fmt"

	"go-harness/util/losslessjson"
)

// TimedStreamChunk pairs one model chunk with its session timestamp
// (dsh TimedStreamChunk in packages/llm/llm/src/assistant-stream.ts:14-17).
//
// The Time is wall-clock milliseconds when the chunk was admitted to the
// durable log. The Chunk is the raw model adapter output verbatim.
type TimedStreamChunk struct {
	Time  int64
	Chunk StreamChunk
}

// AssistantStreamRecord is one compact record embedded in
// `assistant/message` and `assistant/attempt` event data.stream
// (dsh AssistantStreamRecord, packages/llm/llm/src/assistant-stream.ts:20-44).
//
// Wire shape (matches dsh byte-for-byte):
//
//	{type: "text-chunks",      time0, index, dt: number[], texts: string[]}
//	{type: "reasoning-chunks", time0, index, dt: number[], texts: string[]}
//	{type: "tool-call-chunks", time0, index, dt: number[], id, name?, args: string[]}
//	{type: "chunk",            time, chunk: StreamChunk}
//
// Stored as a generic map so losslessjson marshaling preserves the same
// field order the browser fold readers expect (lastAssistantStreamChunk
// and friends read this directly off the wire).
type AssistantStreamRecord = map[string]any

// AssistantStreamAccumulator folds one model-stream attempt into a compact
// stream of records suitable for embedding in a durable assistant event.
//
// Behavior (mirrors dsh AssistantStreamAccumulator in
// packages/llm/llm/src/assistant-stream.ts:100-194):
//
//   - text-delta / reasoning-delta with the same index in adjacent pushes
//     and a safe-integer gap fold into a text-chunks / reasoning-chunks run;
//   - tool-call-delta with the same id (and matching name presence) folds
//     into a tool-call-chunks run;
//   - tool-call-delta with empty id or empty name bypasses packing and is
//     kept as a raw `{type: "chunk"}` record (the run can only carry
//     fully-identified deltas);
//   - block-start, block-end, usage, finish always stay as raw chunk
//     records (RawStreamChunkType = exclude the three delta types).
//
// The accumulator trusts that StreamChunk already conforms to its wire
// shape — adapters validate at the boundary. Validation here only catches
// the runtime invariants Push itself depends on (non-negative index,
// string text/argumentsDelta).
type AssistantStreamAccumulator struct {
	records []mutableStreamRecord
}

// mutableStreamRecord is the in-flight accumulator entry. It carries every
// field any record variant needs so we don't allocate per push. The
// `lastTime` and `hasName` fields are bookkeeping only; Snapshot strips
// them before serializing.
type mutableStreamRecord struct {
	typ string // "text-chunks" | "reasoning-chunks" | "tool-call-chunks" | "chunk"

	// Run members.
	time0 int64
	index int
	dt    []int64

	// text-chunks / reasoning-chunks.
	texts []string

	// tool-call-chunks.
	id      string
	name    string
	hasName bool
	args    []string

	// Raw chunk record.
	time  int64
	chunk StreamChunk

	// Bookkeeping (never serialized).
	lastTime int64
}

// NewAssistantStreamAccumulator creates an empty accumulator.
func NewAssistantStreamAccumulator() *AssistantStreamAccumulator {
	return &AssistantStreamAccumulator{}
}

// Push folds one timed chunk into the compact stream.
// Returns the input verbatim after the optional same-run merge
// (dsh parity — the return value is what AssistantStreamAttempt publishes
// as the live chunk frame).
func (a *AssistantStreamAccumulator) Push(timed TimedStreamChunk) TimedStreamChunk {
	timed.Chunk = snapshotStreamChunk(timed.Chunk)

	switch timed.Chunk.Type {
	case ChunkTextDelta, ChunkReasoningDelta:
		safeIndex(timed.Chunk.Index, timed.Chunk.Type)
		a.foldTextOrReasoningDelta(timed)
	case ChunkToolCallDelta:
		safeIndex(timed.Chunk.Index, timed.Chunk.Type)
		// Empty id bypasses packing (dsh lines 138-141). Empty CallName is
		// treated as "name field absent" — the Go StreamChunk omits the
		// `name` JSON key when CallName is empty, so we cannot tell
		// `name: ''` from `name: undefined`; collapsing both into the
		// "absent" semantic matches the dsh run-boundaries fixture and is
		// the only behavior the actual adapters exercise (either a delta
		// announces a real name on its first push or it never names
		// the call).
		if timed.Chunk.CallID == "" {
			a.appendRaw(timed)
		} else {
			a.foldToolDelta(timed)
		}
	case ChunkBlockStart, ChunkBlockEnd, ChunkUsage, ChunkFinish:
		a.appendRaw(timed)
	default:
		panic(fmt.Sprintf("llm: unreachable chunk type %q in AssistantStreamAccumulator.Push", timed.Chunk.Type))
	}
	return timed
}

// Snapshot returns the compact records detached from the accumulator's
// mutable state. Each call returns a fresh slice with fresh inner arrays
// and fresh inner chunk maps; callers may mutate the returned trees
// without disturbing later snapshots (dsh snapshot, lines 183-193).
func (a *AssistantStreamAccumulator) Snapshot() []AssistantStreamRecord {
	out := make([]AssistantStreamRecord, len(a.records))
	for i, r := range a.records {
		out[i] = r.toRecord()
	}
	return out
}

func (a *AssistantStreamAccumulator) lastRecord() *mutableStreamRecord {
	if len(a.records) == 0 {
		return nil
	}
	return &a.records[len(a.records)-1]
}

func (a *AssistantStreamAccumulator) appendRaw(timed TimedStreamChunk) {
	a.records = append(a.records, mutableStreamRecord{
		typ:   "chunk",
		time:  timed.Time,
		chunk: timed.Chunk,
	})
}

func (a *AssistantStreamAccumulator) foldTextOrReasoningDelta(timed TimedStreamChunk) {
	runType := "text-chunks"
	if timed.Chunk.Type == ChunkReasoningDelta {
		runType = "reasoning-chunks"
	}
	prev := a.lastRecord()
	if prev != nil && prev.typ == runType && prev.index == timed.Chunk.Index {
		if gap := safeGap(prev.lastTime, timed.Time); gap != nil {
			prev.dt = append(prev.dt, *gap)
			prev.texts = append(prev.texts, timed.Chunk.Text)
			prev.lastTime = timed.Time
			return
		}
	}
	a.records = append(a.records, mutableStreamRecord{
		typ:      runType,
		time0:    timed.Time,
		index:    timed.Chunk.Index,
		dt:       []int64{},
		texts:    []string{timed.Chunk.Text},
		lastTime: timed.Time,
	})
}

func (a *AssistantStreamAccumulator) foldToolDelta(timed TimedStreamChunk) {
	prev := a.lastRecord()
	// Same-run fold mirrors dsh AssistantStreamAccumulator.push lines 142-150:
	// same type, same index, same id, matching name presence, matching name
	// value. The current chunk's CallID is guaranteed non-empty (Push routed
	// here only after the bypass check). Empty CallName is treated as
	// "name field absent" (see Push); name parity is then:
	//
	//   prev.hasName=true,  current has name:  names must match
	//   prev.hasName=true,  current absent:    split (names differ)
	//   prev.hasName=false, current has name:  split (names differ)
	//   prev.hasName=false, current absent:    fold (both nameless)
	//
	// dsh Object.hasOwn parity collapses to this because Go's StreamChunk
	// omits the `name` JSON key when CallName is empty.
	currentHasName := timed.Chunk.CallName != ""
	sameName := prev != nil && prev.typ == "tool-call-chunks" &&
		((prev.hasName && currentHasName && prev.name == timed.Chunk.CallName) ||
			(!prev.hasName && !currentHasName))
	canFold := sameName && prev.index == timed.Chunk.Index && prev.id == timed.Chunk.CallID
	if canFold {
		if gap := safeGap(prev.lastTime, timed.Time); gap != nil {
			prev.dt = append(prev.dt, *gap)
			prev.args = append(prev.args, timed.Chunk.ArgumentsDelta)
			prev.lastTime = timed.Time
			return
		}
	}
	a.records = append(a.records, mutableStreamRecord{
		typ:      "tool-call-chunks",
		time0:    timed.Time,
		index:    timed.Chunk.Index,
		dt:       []int64{},
		id:       timed.Chunk.CallID,
		name:     timed.Chunk.CallName,
		hasName:  currentHasName,
		args:     []string{timed.Chunk.ArgumentsDelta},
		lastTime: timed.Time,
	})
}

// safeGap returns next - previous when the gap fits in JavaScript's safe
// integer range (dsh safeGap, lines 94-97). nil otherwise. Go int64
// subtraction is exact, so the only rejection case is overflow outside the
// dsh-consumable range — which the dsh browser would also refuse.
func safeGap(previous, next int64) *int64 {
	gap := next - previous
	if !isSafeInt(gap) {
		return nil
	}
	return &gap
}

// isSafeInt reports whether v fits in JavaScript's safe integer range
// ([-(2^53-1), 2^53-1]). Go int64 always fits, but the check keeps wire
// parity: the dsh browser's lastAssistantStreamChunk uses safe integers
// internally and would reject anything outside the range.
func isSafeInt(v int64) bool {
	const maxSafe = int64(1)<<53 - 1
	return v >= -maxSafe && v <= maxSafe
}

// safeIndex mirrors dsh safeIndex: index must be a non-negative safe integer.
func safeIndex(idx int, label string) {
	if idx < 0 || !isSafeInt(int64(idx)) {
		panic(fmt.Sprintf("llm: %s index must be a non-negative safe integer, got %d", label, idx))
	}
}

// snapshotStreamChunk returns a fresh StreamChunk whose mutating fields are
// detached from the caller's input. This is the lossless-JSON equivalent of
// dsh's `snapshotJsonValue(chunk)` (the chunk was already validated as
// JSON-safe at the adapter boundary; round-tripping through Marshal confirms
// the wire shape and freezes the value against subsequent mutations).
func snapshotStreamChunk(c StreamChunk) StreamChunk {
	b, err := json.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("llm: streamChunk marshal: %v", err))
	}
	if !json.Valid(b) {
		panic("llm: streamChunk produced invalid JSON")
	}
	var out StreamChunk
	if err := json.Unmarshal(b, &out); err != nil {
		panic(fmt.Sprintf("llm: streamChunk unmarshal: %v", err))
	}
	return out
}

// chunkValue serializes a StreamChunk to a map[string]any with json.Number
// preserved. The browser's fold readers (lastAssistantStreamChunk,
// assistantStreamChunks, etc.) read this object directly off the wire, so
// the lossless round-trip guarantees the same shape every Go adapter
// produces reaches the client without surprise field renames.
func chunkValue(c StreamChunk) map[string]any {
	b, err := json.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("llm: streamChunk marshal: %v", err))
	}
	v, err := losslessjson.Unmarshal(b)
	if err != nil {
		panic(fmt.Sprintf("llm: streamChunk unmarshal: %v", err))
	}
	m, ok := v.(map[string]any)
	if !ok {
		panic("llm: streamChunk value must be a JSON object")
	}
	return m
}

// toRecord serializes one mutableStreamRecord to the wire map.
// Mirrors dsh snapshot lines 184-191 (shallow copy + array copy +
// strip lastTime).
func (r mutableStreamRecord) toRecord() AssistantStreamRecord {
	switch r.typ {
	case "text-chunks", "reasoning-chunks":
		return map[string]any{
			"type":  r.typ,
			"time0": r.time0,
			"index": int64(r.index),
			"dt":    int64SliceToAny(r.dt),
			"texts": stringSliceToAny(r.texts),
		}
	case "tool-call-chunks":
		m := AssistantStreamRecord{
			"type":  "tool-call-chunks",
			"time0": r.time0,
			"index": int64(r.index),
			"dt":    int64SliceToAny(r.dt),
			"id":    r.id,
			"args":  stringSliceToAny(r.args),
		}
		// name presence parity with dsh (`...name === undefined ? {} : { name }`):
		// omit the key entirely when the run never carried a name.
		if r.hasName {
			m["name"] = r.name
		}
		return m
	case "chunk":
		return AssistantStreamRecord{
			"type":  "chunk",
			"time":  r.time,
			"chunk": chunkValue(r.chunk),
		}
	}
	panic(fmt.Sprintf("llm: unreachable mutableStreamRecord type %q", r.typ))
}

func int64SliceToAny(s []int64) []any {
	if s == nil {
		return []any{}
	}
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func stringSliceToAny(s []string) []any {
	if s == nil {
		return []any{}
	}
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
