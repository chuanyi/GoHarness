package agentloop

import (
	"context"
	"encoding/json"
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
)

// streamWireAdapter yields a deterministic 5-chunk stream: block-start,
// text-delta "hello ", block-end, usage, finish. The script-driven
// adapter is sufficient for asserting that agent-loop emits
// `assistant/message.data.stream` in the dsh wire shape — the user-side
// `lastAssistantStreamChunk(stream, 'usage')` fold depends on this.
type streamWireAdapter struct {
	calls int
}

func (s *streamWireAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	s.calls++
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "hello "}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{
		Type:  llm.ChunkBlockEnd,
		Index: 0,
		Block: &llm.ContentBlock{Type: llm.BlockText, Text: "hello "},
	}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{
		Type:  llm.ChunkUsage,
		Usage: &llm.TokenUsage{InputTokens: 7, OutputTokens: 3, CacheReadTokens: 2},
	}); err != nil {
		return err
	}
	return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishStop})
}

// TestAssistantMessage_StreamFieldIsRequired locks the dsh contract
// `assistant/message.data.stream` must be present and well-formed. The
// browser token-meter reads `streamUsage(event.data.stream)` directly;
// a missing field crashes lastAssistantStreamChunk on `stream.length`.
// Regression: prior to the AssistantStreamAccumulator wire fix, this
// field was omitted from the Go emit and the UI fold unit threw
// `TypeError: Cannot read properties of undefined (reading 'length')`
// on every assistant/message arrival.
func TestAssistantMessage_StreamFieldIsRequired(t *testing.T) {
	ctx := BootForTest(t, &streamWireAdapter{})
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID: "agent_stream", Provider: "test", Model: "m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	// Locate the assistant/message event on the durable log.
	var msg session.Event
	found := false
	for _, ev := range a.Session().Events() {
		if ev.Type == "assistant/message" {
			msg = ev
			found = true
			break
		}
	}
	if !found {
		t.Fatal("assistant/message event missing from session log")
	}

	data, ok := msg.Data.(map[string]any)
	if !ok {
		t.Fatalf("assistant/message data must decode to map, got %T", msg.Data)
	}
	stream, present := data["stream"]
	if !present {
		t.Fatalf("assistant/message.data.stream is missing — the dsh fold unit lastAssistantStreamChunk(stream, 'usage') crashes with `Cannot read properties of undefined (reading 'length')` when this field is absent")
	}
	if stream == nil {
		t.Fatalf("assistant/message.data.stream is null — must be [] (or a non-empty array)")
	}

	records, ok := stream.([]any)
	if !ok {
		t.Fatalf("data.stream must be a JSON array, got %T", stream)
	}
	if len(records) == 0 {
		t.Fatalf("data.stream is empty; the 4-chunk stream (block-start + text-delta + block-end + usage + finish) must fold into at least one text-chunks run plus raw usage/finish records")
	}

	// Walk records: must include at least one text-chunks run carrying the
	// adapter's "hello " text, plus raw records for usage + finish so
	// lastAssistantStreamChunk(stream, 'usage') and
	// lastAssistantStreamChunk(stream, 'finish') both succeed.
	var (
		sawTextRun  bool
		sawUsageRaw bool
		sawFinish   bool
	)
	for i, rec := range records {
		m, ok := rec.(map[string]any)
		if !ok {
			t.Fatalf("record[%d] must decode to map, got %T", i, rec)
		}
		switch m["type"] {
		case "text-chunks":
			sawTextRun = true
			texts, ok := m["texts"].([]any)
			if !ok || len(texts) == 0 {
				t.Errorf("text-chunks record[%d] missing texts", i)
				continue
			}
			joined := ""
			for _, s := range texts {
				if str, ok := s.(string); ok {
					joined += str
				}
			}
			if joined != "hello " {
				t.Errorf("text-chunks record[%d] texts joined = %q, want %q", i, joined, "hello ")
			}
		case "chunk":
			chunk, ok := m["chunk"].(map[string]any)
			if !ok {
				t.Errorf("chunk record[%d] missing chunk map", i)
				continue
			}
			switch chunk["type"] {
			case "usage":
				sawUsageRaw = true
				usage, ok := chunk["usage"].(map[string]any)
				if !ok {
					t.Errorf("usage record[%d] missing usage map", i)
					continue
				}
				// session.Event.Data is losslessjson.Value, so numbers
				// arrive as json.Number. Compare against the literal
				// form the browser sees on the wire.
				if usage["inputTokens"] != json.Number("7") {
					t.Errorf("usage.inputTokens = %v (%T), want json.Number(7)", usage["inputTokens"], usage["inputTokens"])
				}
			case "finish":
				sawFinish = true
			}
		}
	}
	if !sawTextRun {
		t.Errorf("expected at least one text-chunks run; got types: %v", recordTypes(records))
	}
	if !sawUsageRaw {
		t.Errorf("expected at least one raw usage chunk record; got types: %v", recordTypes(records))
	}
	if !sawFinish {
		t.Errorf("expected at least one raw finish chunk record; got types: %v", recordTypes(records))
	}
}

// TestAssistantMessage_StreamOnInterruptedMessage: the cancel-mid-stream
// emit path (loop.go:1060-1083) must also carry data.stream. Without
// it, a canceled turn replays through the same crash on the next
// session load.
func TestAssistantMessage_StreamOnInterruptedMessage(t *testing.T) {
	// Adapter yields two text deltas, then cancels. The agent-loop's
	// FinishAborted branch (loop.go:1100-1133) must emit the interrupted
	// assistant/message with stream set.
	cancelAdapter := &cancelAfterFirstAdapter{}
	ctx := BootForTest(t, cancelAdapter)
	reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")

	a, err := reg.Create(ctx, agent.CreateAgentOptions{
		ID: "agent_cancel", Provider: "test", Model: "m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(llm.NewUserMessage("hi")); err != nil {
		t.Fatal(err)
	}
	<-a.WhenIdle()

	var msg session.Event
	found := false
	for _, ev := range a.Session().Events() {
		if ev.Type == "assistant/message" {
			msg = ev
			found = true
			break
		}
	}
	if !found {
		t.Fatal("interrupted assistant/message missing — abort path skipped message entirely")
	}
	data, ok := msg.Data.(map[string]any)
	if !ok {
		t.Fatalf("data must be map, got %T", msg.Data)
	}
	if interrupted, _ := data["interrupted"].(bool); !interrupted {
		t.Errorf("expected interrupted=true, got %v", data["interrupted"])
	}
	if _, ok := data["stream"]; !ok {
		t.Errorf("interrupted assistant/message.data.stream missing — same fold crash applies on replay")
	}
}

type cancelAfterFirstAdapter struct {
	calls int
}

func (s *cancelAfterFirstAdapter) Stream(_ context.Context, opts llm.GenerateOptions, yield func(llm.StreamChunk) error) error {
	s.calls++
	if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText}); err != nil {
		return err
	}
	if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: 0, Text: "part"}); err != nil {
		return err
	}
	// Drop the abort into the chunk stream so the loop sees FinishAborted
	// (mirrors how LlmRuntime normalizes ctx.Done into a finish chunk at
	// runtime.go:362-365 in the cancel path).
	if err := yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: llm.FinishAborted}); err != nil {
		return err
	}
	return nil
}

func recordTypes(records []any) []string {
	out := make([]string, 0, len(records))
	for _, rec := range records {
		if m, ok := rec.(map[string]any); ok {
			if t, ok := m["type"].(string); ok {
				out = append(out, t)
			}
		}
	}
	return out
}
