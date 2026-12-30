package llm

import (
	"bytes"
	"encoding/json"
	"testing"

	"go-harness/util/losslessjson"
)

// TestAssistantStreamAccumulator_TextAndToolRun: dsh parity for the
// canonical interleaved case (assistant-stream.spec.ts:23-66) — three
// text-delta chunks fold into one text-chunks run with two dt gaps, two
// tool-call-delta chunks fold into one tool-call-chunks run with one dt
// gap, and the finish chunk stays as a raw {type:"chunk"} record.
func TestAssistantStreamAccumulator_TextAndToolRun(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1000, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "hel"}})
	acc.Push(TimedStreamChunk{Time: 1006, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "lo"}})
	acc.Push(TimedStreamChunk{Time: 1008, Chunk: StreamChunk{
		Type: ChunkToolCallDelta, Index: 1, CallID: "call-1", CallName: "run_code", ArgumentsDelta: "{",
	}})
	acc.Push(TimedStreamChunk{Time: 1011, Chunk: StreamChunk{
		Type: ChunkToolCallDelta, Index: 1, CallID: "call-1", CallName: "run_code", ArgumentsDelta: "}",
	}})
	acc.Push(TimedStreamChunk{Time: 1020, Chunk: StreamChunk{Type: ChunkFinish, Reason: "stop"}})

	got := acc.Snapshot()
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if r := got[0]; r["type"] != "text-chunks" {
		t.Fatalf("got[0].type = %v, want text-chunks", r["type"])
	} else {
		if r["time0"] != int64(1000) || r["index"] != int64(0) {
			t.Errorf("got[0] head = (%v, %v), want (1000, 0)", r["time0"], r["index"])
		}
		if !equalInt64Slice(t, r["dt"], []int64{6}) {
			t.Errorf("got[0].dt = %v, want [6]", r["dt"])
		}
		if !equalStringSlice(t, r["texts"], []string{"hel", "lo"}) {
			t.Errorf("got[0].texts = %v, want [hel lo]", r["texts"])
		}
	}
	if r := got[1]; r["type"] != "tool-call-chunks" {
		t.Fatalf("got[1].type = %v, want tool-call-chunks", r["type"])
	} else {
		if r["time0"] != int64(1008) || r["index"] != int64(1) {
			t.Errorf("got[1] head = (%v, %v), want (1008, 1)", r["time0"], r["index"])
		}
		if r["id"] != "call-1" {
			t.Errorf("got[1].id = %v, want call-1", r["id"])
		}
		if r["name"] != "run_code" {
			t.Errorf("got[1].name = %v, want run_code", r["name"])
		}
		if !equalInt64Slice(t, r["dt"], []int64{3}) {
			t.Errorf("got[1].dt = %v, want [3]", r["dt"])
		}
		if !equalStringSlice(t, r["args"], []string{"{", "}"}) {
			t.Errorf("got[1].args = %v, want [{ }]", r["args"])
		}
	}
	if r := got[2]; r["type"] != "chunk" {
		t.Fatalf("got[2].type = %v, want chunk", r["type"])
	} else {
		if r["time"] != int64(1020) {
			t.Errorf("got[2].time = %v, want 1020", r["time"])
		}
		chunk, ok := r["chunk"].(map[string]any)
		if !ok {
			t.Fatalf("got[2].chunk must be a map, got %T", r["chunk"])
		}
		if chunk["type"] != "finish" {
			t.Errorf("got[2].chunk.type = %v, want finish", chunk["type"])
		}
	}
}

// TestAssistantStreamAccumulator_SnapshotDetaches: every call returns
// fresh slices so a caller can mutate the snapshot without disturbing
// later snapshots (dsh assistant-stream.spec.ts:68-86).
func TestAssistantStreamAccumulator_SnapshotDetaches(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 10, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "a"}})
	acc.Push(TimedStreamChunk{Time: 11, Chunk: StreamChunk{Type: ChunkUsage, Usage: &TokenUsage{InputTokens: 3, OutputTokens: 2}}})

	first := acc.Snapshot()
	acc.Push(TimedStreamChunk{Time: 12, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "b"}})
	second := acc.Snapshot()

	if len(first) != 2 {
		t.Errorf("first.len = %d, want 2", len(first))
	}
	if len(second) != 3 {
		t.Errorf("second.len = %d, want 3", len(second))
	}

	// Mutating first must not leak into second.
	firstTexts := first[0]["texts"].([]any)
	firstTexts[0] = "MUTATED"
	if secondTexts := second[0]["texts"].([]any); secondTexts[0] != "a" {
		t.Errorf("second leaked: %v", secondTexts)
	}

	// Mutating first's outer slice must not affect second's slice.
	first[0]["dt"] = []any{"nonsense"}
	if secondDt := second[0]["dt"]; secondDt == nil {
		t.Errorf("second.dt was cleared by mutating first")
	}
}

// TestAssistantStreamAccumulator_SnapshotDetachesRawChunk: the chunk
// inside a raw {type:"chunk"} record is also detached, so mutating the
// input StreamChunk after push does not leak into later snapshots
// (dsh assistant-stream.spec.ts:88-100).
func TestAssistantStreamAccumulator_SnapshotDetachesRawChunk(t *testing.T) {
	usage := &TokenUsage{InputTokens: 3, OutputTokens: 2}
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 11, Chunk: StreamChunk{Type: ChunkUsage, Usage: usage}})

	first := acc.Snapshot()
	usage.InputTokens = 99 // mutate after push

	chunk := first[0]["chunk"].(map[string]any)
	usageField, ok := chunk["usage"].(map[string]any)
	if !ok {
		t.Fatalf("chunk.usage must be a map, got %T", chunk["usage"])
	}
	if usageField["inputTokens"] != json.Number("3") {
		t.Errorf("snapshot leaked: inputTokens = %v, want 3", usageField["inputTokens"])
	}
}

// TestAssistantStreamAccumulator_RunBoundaries: dsh parity for run
// splits when index / type / id / name change
// (assistant-stream.spec.ts:102-145).
func TestAssistantStreamAccumulator_RunBoundaries(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkReasoningDelta, Index: 0, Text: "r1"}})
	acc.Push(TimedStreamChunk{Time: 2, Chunk: StreamChunk{Type: ChunkReasoningDelta, Index: 0, Text: "r2"}})
	// type switch → new run
	acc.Push(TimedStreamChunk{Time: 3, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "a"}})
	// index switch → new run
	acc.Push(TimedStreamChunk{Time: 4, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 1, Text: "b"}})
	// tool-call-delta id=one, no name
	acc.Push(TimedStreamChunk{Time: 5, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "one", ArgumentsDelta: "{"}})
	acc.Push(TimedStreamChunk{Time: 6, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "one", ArgumentsDelta: "}"}})
	// tool-call-delta id=one, name=read → same id, different name presence: dsh
	// Object.hasOwn parity says previous had no name; new has name → split.
	acc.Push(TimedStreamChunk{Time: 7, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "one", CallName: "read", ArgumentsDelta: ""}})
	// tool-call-delta id=two → new run by id.
	acc.Push(TimedStreamChunk{Time: 8, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 1, CallID: "two", CallName: "read", ArgumentsDelta: "x"}})
	// safeGap fails: gap = MAX_SAFE_INTEGER - 8 → still safe, should fold.
	acc.Push(TimedStreamChunk{Time: 9007199254740991, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 1, Text: "far"}})
	// then a chunk at MIN_SAFE_INTEGER → gap unsafe → new run.
	acc.Push(TimedStreamChunk{Time: -9007199254740991, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 1, Text: "apart"}})

	got := acc.Snapshot()
	if len(got) != 8 {
		t.Fatalf("len = %d, want 8", len(got))
	}
	wantTypes := []string{
		"reasoning-chunks",
		"text-chunks",
		"text-chunks",
		"tool-call-chunks",
		"tool-call-chunks",
		"tool-call-chunks",
		"text-chunks",
		"text-chunks",
	}
	for i, want := range wantTypes {
		if got[i]["type"] != want {
			t.Errorf("got[%d].type = %v, want %s", i, got[i]["type"], want)
		}
	}
}

// TestAssistantStreamAccumulator_RejectsUnsafeIndex: a negative index
// triggers safeIndex panic (dsh safeIndex parity,
// assistant-stream.spec.ts:159-160).
func TestAssistantStreamAccumulator_RejectsUnsafeIndex(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic on negative index")
		}
	}()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkTextDelta, Index: -1, Text: "x"}})
}

// TestAssistantStreamAccumulator_RawBypassEmptyId: a tool-call-delta
// with empty id bypasses packing and stays as a raw {type:"chunk"}
// record (dsh assistant-stream.spec.ts:166-168 + 195-204).
func TestAssistantStreamAccumulator_RawBypassEmptyId(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "", ArgumentsDelta: "{}"}})

	got := acc.Snapshot()
	if len(got) != 1 || got[0]["type"] != "chunk" {
		t.Fatalf("bypass failed: got %+v", got)
	}
}

// TestAssistantStreamAccumulator_EmptyNameTreatedAsAbsent: a
// tool-call-delta with non-empty id but empty CallName is treated as
// "name field absent" and packs into a tool-call-chunks run without a
// `name` key (the dsh fixture from assistant-stream.spec.ts:102-145,
// where chunks without a `name` field fold into a run whose record
// has no `name` key). The Go port cannot distinguish `name: ”` from
// `name: undefined` because StreamChunk uses omitempty; collapsing both
// to "absent" matches the run-boundaries fixture and the only behavior
// real adapters exercise.
func TestAssistantStreamAccumulator_EmptyNameTreatedAsAbsent(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", ArgumentsDelta: "{"}})
	acc.Push(TimedStreamChunk{Time: 2, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", ArgumentsDelta: "}"}})

	got := acc.Snapshot()
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1 (absent-name fold)", len(got))
	}
	if got[0]["type"] != "tool-call-chunks" {
		t.Fatalf("type = %v, want tool-call-chunks", got[0]["type"])
	}
	if _, hasName := got[0]["name"]; hasName {
		t.Errorf("name key should be absent, got %v", got[0]["name"])
	}
}

// TestAssistantStreamAccumulator_ToolRunNameChangeSplits: when the name
// on a tool-call-delta changes mid-stream, packing breaks and a new run
// starts (dsh sameName parity).
func TestAssistantStreamAccumulator_ToolRunNameChangeSplits(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", CallName: "first", ArgumentsDelta: "{"}})
	acc.Push(TimedStreamChunk{Time: 2, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", CallName: "second", ArgumentsDelta: "}"}})

	got := acc.Snapshot()
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2 (name change should split)", len(got))
	}
	if got[0]["name"] != "first" || got[1]["name"] != "second" {
		t.Errorf("name mutation leaked across runs: %v / %v", got[0]["name"], got[1]["name"])
	}
}

// TestAssistantStreamAccumulator_ToolRunNameDropSplits: a chunk with
// non-empty id but empty name AFTER a packed run starts a fresh run
// (dsh sameName parity: prev.name="read" vs current CallName="" →
// names differ → new run). The first run stays intact with its name
// key; the new run carries no name key.
func TestAssistantStreamAccumulator_ToolRunNameDropSplits(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", CallName: "read", ArgumentsDelta: "{"}})
	acc.Push(TimedStreamChunk{Time: 2, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", CallName: "read", ArgumentsDelta: "}"}})
	// Empty name after packing: name diverges → new run (no name key).
	acc.Push(TimedStreamChunk{Time: 3, Chunk: StreamChunk{Type: ChunkToolCallDelta, Index: 0, CallID: "c", ArgumentsDelta: "x"}})

	got := acc.Snapshot()
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0]["type"] != "tool-call-chunks" || got[0]["name"] != "read" {
		t.Errorf("got[0] = %+v, want tool-call-chunks name=read", got[0])
	}
	if got[1]["type"] != "tool-call-chunks" {
		t.Errorf("got[1].type = %v, want tool-call-chunks", got[1]["type"])
	}
	if _, hasName := got[1]["name"]; hasName {
		t.Errorf("got[1] should have no name key, got %v", got[1]["name"])
	}
}

// TestAssistantStreamAccumulator_TextRunGapOverflowSplits: when the gap
// between two text-delta pushes overflows the safe-integer range, the
// fold breaks and a new run starts (dsh safeGap parity).
func TestAssistantStreamAccumulator_TextRunGapOverflowSplits(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "a"}})
	acc.Push(TimedStreamChunk{Time: 1 + (int64(1) << 53), Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "b"}})

	got := acc.Snapshot()
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2 (gap overflow should split)", len(got))
	}
}

// TestAssistantStreamAccumulator_BlockStartUsageFinishStayRaw: raw chunk
// types always stay raw (dsh RawStreamChunkType parity).
func TestAssistantStreamAccumulator_BlockStartUsageFinishStayRaw(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1, Chunk: StreamChunk{Type: ChunkBlockStart, Index: 0, BlockType: BlockText}})
	acc.Push(TimedStreamChunk{Time: 2, Chunk: StreamChunk{Type: ChunkUsage, Usage: &TokenUsage{InputTokens: 1, OutputTokens: 1}}})
	acc.Push(TimedStreamChunk{Time: 3, Chunk: StreamChunk{Type: ChunkFinish, Reason: "stop"}})

	got := acc.Snapshot()
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	for i, r := range got {
		if r["type"] != "chunk" {
			t.Errorf("got[%d].type = %v, want chunk", i, r["type"])
		}
	}
}

// TestAssistantStreamAccumulator_WireShapeRoundTrip: the snapshot must
// serialize through losslessjson with the exact dsh wire shape — no
// field renames, no extra fields, no integer→float drift. This is the
// primary regression lock for the assistant/message.data.stream bug.
func TestAssistantStreamAccumulator_WireShapeRoundTrip(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	acc.Push(TimedStreamChunk{Time: 1000, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "hel"}})
	acc.Push(TimedStreamChunk{Time: 1006, Chunk: StreamChunk{Type: ChunkTextDelta, Index: 0, Text: "lo"}})
	acc.Push(TimedStreamChunk{Time: 1008, Chunk: StreamChunk{
		Type: ChunkToolCallDelta, Index: 1, CallID: "call-1", CallName: "run_code", ArgumentsDelta: "{}",
	}})
	acc.Push(TimedStreamChunk{Time: 1020, Chunk: StreamChunk{Type: ChunkUsage, Usage: &TokenUsage{InputTokens: 5, OutputTokens: 3}}})
	acc.Push(TimedStreamChunk{Time: 1021, Chunk: StreamChunk{Type: ChunkFinish, Reason: "stop"}})

	wire, err := losslessjson.Marshal(acc.Snapshot())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Use UseNumber so integer literals survive as json.Number — the
	// browser fold readers treat the wire as lossless JSON, so the test
	// must too.
	dec := json.NewDecoder(bytes.NewReader(wire))
	dec.UseNumber()
	var decoded []any
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("unmarshal: %v\nraw: %s", err, wire)
	}
	if len(decoded) != 4 {
		t.Fatalf("decoded len = %d, want 4 (text-chunks, tool-call-chunks, usage-chunk, finish-chunk)\nraw: %s", len(decoded), wire)
	}

	textRun := decoded[0].(map[string]any)
	if textRun["type"] != "text-chunks" {
		t.Errorf("decoded[0].type = %v, want text-chunks", textRun["type"])
	}
	dt := textRun["dt"].([]any)
	if dt[0] != json.Number("6") {
		t.Errorf("decoded[0].dt[0] = %v (%T), want json.Number(6)", dt[0], dt[0])
	}
	texts := textRun["texts"].([]any)
	if texts[0] != "hel" || texts[1] != "lo" {
		t.Errorf("decoded[0].texts = %v, want [hel lo]", texts)
	}

	toolRun := decoded[1].(map[string]any)
	if toolRun["type"] != "tool-call-chunks" {
		t.Errorf("decoded[1].type = %v, want tool-call-chunks", toolRun["type"])
	}
	if toolRun["name"] != "run_code" {
		t.Errorf("decoded[1].name = %v, want run_code", toolRun["name"])
	}
	args := toolRun["args"].([]any)
	if args[0] != "{}" {
		t.Errorf("decoded[1].args[0] = %v, want {}", args[0])
	}

	usageRec := decoded[2].(map[string]any)
	if usageRec["type"] != "chunk" {
		t.Errorf("decoded[2].type = %v, want chunk", usageRec["type"])
	}
	if usageRec["time"] != json.Number("1020") {
		t.Errorf("decoded[2].time = %v, want 1020", usageRec["time"])
	}
	usageChunk := usageRec["chunk"].(map[string]any)
	if usageChunk["type"] != "usage" {
		t.Errorf("decoded[2].chunk.type = %v, want usage", usageChunk["type"])
	}
	usageMap := usageChunk["usage"].(map[string]any)
	if usageMap["inputTokens"] != json.Number("5") {
		t.Errorf("decoded[2].chunk.usage.inputTokens = %v, want 5", usageMap["inputTokens"])
	}

	finishRec := decoded[3].(map[string]any)
	if finishRec["type"] != "chunk" {
		t.Errorf("decoded[3].type = %v, want chunk", finishRec["type"])
	}
	finishChunk := finishRec["chunk"].(map[string]any)
	if finishChunk["type"] != "finish" {
		t.Errorf("decoded[3].chunk.type = %v, want finish", finishChunk["type"])
	}
	if finishRec["time"] != json.Number("1021") {
		t.Errorf("decoded[3].time = %v, want 1021", finishRec["time"])
	}
}

// TestAssistantStreamAccumulator_EmptySnapshot: an untouched accumulator
// returns an empty (non-nil) slice so the wire field is `[]`, never
// `null`. lastAssistantStreamChunk reads `stream.length` and crashes on
// undefined; an empty array passes through cleanly.
func TestAssistantStreamAccumulator_EmptySnapshot(t *testing.T) {
	acc := NewAssistantStreamAccumulator()
	got := acc.Snapshot()
	if got == nil {
		t.Fatal("Snapshot returned nil; want non-nil empty slice so wire stays []")
	}
	if len(got) != 0 {
		t.Errorf("len = %d, want 0", len(got))
	}
	wire, err := losslessjson.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(wire) != "[]" {
		t.Errorf("wire = %s, want []", wire)
	}
}

func equalInt64Slice(t *testing.T, got any, want []int64) bool {
	t.Helper()
	slice, ok := got.([]any)
	if !ok {
		t.Errorf("expected []any, got %T", got)
		return false
	}
	if len(slice) != len(want) {
		return false
	}
	for i, v := range slice {
		n, ok := v.(int64)
		if !ok {
			t.Errorf("[%d] = %T, want int64", i, v)
			return false
		}
		if n != want[i] {
			return false
		}
	}
	return true
}

func equalStringSlice(t *testing.T, got any, want []string) bool {
	t.Helper()
	slice, ok := got.([]any)
	if !ok {
		t.Errorf("expected []any, got %T", got)
		return false
	}
	if len(slice) != len(want) {
		return false
	}
	for i, v := range slice {
		s, ok := v.(string)
		if !ok {
			t.Errorf("[%d] = %T, want string", i, v)
			return false
		}
		if s != want[i] {
			return false
		}
	}
	return true
}
