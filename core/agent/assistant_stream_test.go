package agent

import (
	"encoding/json"
	"testing"

	"go-harness/llm/llm"
)

// TestAssistantStreamFrame_RequiredFieldsSurviveZero — the FE's
// ClientAssistantStream.acceptFrame rebaselines when
// `frame.index !== attempt.nextIndex` (assistant-stream.ts:139) and
// when the revision gap detector spots a missing rev. If `index` or
// `revision` is dropped because the struct uses omitempty on a zero
// value, the FIRST chunk (index: 0) or a replacement-Agent frame
// (revision: 1) would trigger a phantom rebaseline.
//
// This test guards the wire-shape contract — fail loudly if anyone
// re-adds omitempty to the shared fields.
func TestAssistantStreamFrame_RequiredFieldsSurviveZero(t *testing.T) {
	cases := []struct {
		name     string
		frame    AssistantStreamFrame
		required []string
	}{
		{
			name: "start frame with rev=1 carries revision field",
			frame: AssistantStreamFrame{
				Type:      "start",
				AttemptID: "sess-abc:1",
				Revision:  1,
				Turn:      0,
				Step:      0,
				Index:     0,
			},
			required: []string{"attemptId", "revision", "index"},
		},
		{
			name: "first chunk (index:0) keeps index field",
			frame: AssistantStreamFrame{
				Type:      "chunk",
				AttemptID: "sess-abc:1",
				Revision:  2,
				Turn:      1,
				Step:      0,
				Index:     0, // dense zero-based
				Time:      1700000000000,
				Chunk:     &llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "hi"},
			},
			required: []string{"attemptId", "revision", "index", "time", "chunk"},
		},
		{
			name: "end frame with index=4 keeps index field",
			frame: AssistantStreamFrame{
				Type:      "end",
				AttemptID: "sess-abc:1",
				Revision:  6,
				Turn:      1,
				Step:      0,
				Index:     4, // total chunks emitted
				Outcome: &AssistantStreamOutcome{
					Kind:      "committed",
					EventType: "assistant/message",
					Seq:       42,
				},
			},
			required: []string{"attemptId", "revision", "index", "outcome"},
		},
		{
			name: "abandoned end with seq=0 (no committed seq)",
			frame: AssistantStreamFrame{
				Type:      "end",
				AttemptID: "sess-abc:2",
				Revision:  2,
				Index:     0,
				Outcome:   &AssistantStreamOutcome{Kind: "abandoned"},
			},
			required: []string{"attemptId", "revision", "index", "outcome"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.frame)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			for _, key := range tc.required {
				if _, ok := got[key]; !ok {
					t.Errorf("required field %q missing from JSON %s", key, string(raw))
				}
			}
			// type tag is always present
			if got["type"] != tc.frame.Type {
				t.Errorf("type field = %v, want %q", got["type"], tc.frame.Type)
			}
		})
	}
}

// TestAssistantStreamAttempt_PushEmitsDenseIndices verifies the
// recorder publishes indices 0, 1, 2, ... in Push() order (dsh parity).
// The FE's attempt.nextIndex tracks the next expected index, so a
// missed or duplicated index would force a rebaseline.
func TestAssistantStreamAttempt_PushEmitsDenseIndices(t *testing.T) {
	var got []int
	var attempts []string
	attempt := NewAssistantStreamAttempt(
		"sess-test", 1,
		func() int { return 1 }, // nextRevision
		0, 0,
		func(frame AssistantStreamFrame) {
			if frame.Type == "chunk" {
				got = append(got, frame.Index)
			}
			attempts = append(attempts, frame.Type)
		},
	)
	attempt.Start()
	attempt.Push(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "a"})
	attempt.Push(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "b"})
	attempt.Push(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "c"})

	want := []int{0, 1, 2}
	if len(got) != len(want) {
		t.Fatalf("got %d chunks, want %d (frames: %v)", len(got), len(want), attempts)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("chunk[%d].index = %d, want %d", i, got[i], want[i])
		}
	}

	if attempts[0] != "start" {
		t.Errorf("first emitted frame = %q, want start", attempts[0])
	}
	if len(attempts) != 4 {
		t.Errorf("total frames = %d, want 4 (start + 3 chunks)", len(attempts))
	}
}

// TestAssistantStreamAttempt_SettleEmitsCommittedEnd verifies Settle
// publishes an end frame with the durable settlement's seq cited in
// the outcome. The FE's acceptFrame matches this end on seq+eventType
// to retire the transient rows (assistant-stream.ts:172-180).
func TestAssistantStreamAttempt_SettleEmitsCommittedEnd(t *testing.T) {
	var endFrame *AssistantStreamFrame
	attempt := NewAssistantStreamAttempt(
		"sess-test", 1,
		func() int { return 1 },
		0, 0,
		func(frame AssistantStreamFrame) {
			if frame.Type == "end" {
				f := frame
				endFrame = &f
			}
		},
	)
	attempt.Start()
	attempt.Push(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "x"})
	attempt.Settle("assistant/message", func() int64 { return 99 })

	if endFrame == nil {
		t.Fatal("no end frame emitted")
	}
	if endFrame.Outcome == nil {
		t.Fatal("end frame missing outcome")
	}
	if endFrame.Outcome.Kind != "committed" {
		t.Errorf("outcome.kind = %q, want committed", endFrame.Outcome.Kind)
	}
	if endFrame.Outcome.EventType != "assistant/message" {
		t.Errorf("outcome.eventType = %q, want assistant/message", endFrame.Outcome.EventType)
	}
	if endFrame.Outcome.Seq != 99 {
		t.Errorf("outcome.seq = %d, want 99", endFrame.Outcome.Seq)
	}
	if endFrame.Index != 1 {
		t.Errorf("end.index = %d, want 1 (one chunk emitted)", endFrame.Index)
	}
	if !attempt.Ended() {
		t.Error("Ended() = false after Settle, want true")
	}
}

// TestAssistantStreamAttempt_AbandonEmitsAbandonedEnd verifies the
// no-durable-settlement path (e.g. cancel-mid-stream with zero
// visible prefix).
func TestAssistantStreamAttempt_AbandonEmitsAbandonedEnd(t *testing.T) {
	var endFrame *AssistantStreamFrame
	attempt := NewAssistantStreamAttempt(
		"sess-test", 1,
		func() int { return 1 },
		0, 0,
		func(frame AssistantStreamFrame) {
			if frame.Type == "end" {
				f := frame
				endFrame = &f
			}
		},
	)
	attempt.Start()
	attempt.Abandon()

	if endFrame == nil || endFrame.Outcome == nil {
		t.Fatal("abandon produced no end frame")
	}
	if endFrame.Outcome.Kind != "abandoned" {
		t.Errorf("outcome.kind = %q, want abandoned", endFrame.Outcome.Kind)
	}
	if !attempt.Ended() {
		t.Error("Ended() = false after Abandon")
	}
}
