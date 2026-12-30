//go:build e2e

// e2e tests for openairesponses against a real OpenAI-compatible
// endpoint. Skipped unless both E2E_OPENAI_BASE_URL and
// E2E_OPENAI_API_KEY are set in the environment:
//
//   E2E_OPENAI_BASE_URL=https://api.minimax.cn/v1 \
//   E2E_OPENAI_API_KEY=sk-... \
//   E2E_OPENAI_MODEL=gpt-4o-mini \
//   go test -tags=e2e ./llm/openairesponses/...
//
// Run after openairesponses_test.go (fixture) is green. These exercise
// the live wire (auth, prompt_cache_key, /responses SSE, function_call
// item id pairing, reasoning signature persistence).
package openairesponses

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"go-harness/llm/llm"
)

func e2eOpenAIConfig(t *testing.T) (base, key, model string) {
	t.Helper()
	base = os.Getenv("E2E_OPENAI_BASE_URL")
	key = os.Getenv("E2E_OPENAI_API_KEY")
	if base == "" || key == "" {
		t.Skip("set E2E_OPENAI_BASE_URL and E2E_OPENAI_API_KEY to run e2e tests")
	}
	model = os.Getenv("E2E_OPENAI_MODEL")
	if model == "" {
		model = "gpt-4o-mini"
	}
	return base, key, model
}

func TestE2E_TextCompletion(t *testing.T) {
	base, key, model := e2eOpenAIConfig(t)
	client := &http.Client{Timeout: 60 * time.Second}
	var chunks []llm.StreamChunk
	err := Stream(context.Background(), client, Request{
		BaseURL: base, APIKey: key, ErrPrefix: "e2e",
		Options: llm.GenerateOptions{
			Model:    model,
			System:   "You are terse. Reply in 6 words or fewer.",
			Messages: []llm.Message{llm.NewUserMessage("Capital of France?")},
			MaxTokens: 64,
			SessionID: "e2e-session-1",
		},
		DefaultMaxTokens: 256,
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var text string
	var usage *llm.TokenUsage
	var finish *llm.StreamChunk
	for i := range chunks {
		switch chunks[i].Type {
		case llm.ChunkTextDelta:
			text += chunks[i].Text
		case llm.ChunkUsage:
			usage = chunks[i].Usage
		case llm.ChunkFinish:
			finish = &chunks[i]
		}
	}
	if finish == nil {
		t.Fatalf("no finish chunk")
	}
	if finish.Reason != llm.FinishStop {
		t.Fatalf("finish reason = %s, want %s (finish: %+v)", finish.Reason, llm.FinishStop, finish)
	}
	if text == "" {
		t.Fatalf("empty text across %d chunks: %+v", len(chunks), chunks)
	}
	if usage == nil || usage.InputTokens == 0 || usage.OutputTokens == 0 {
		t.Fatalf("usage not populated: %+v", usage)
	}
	t.Logf("text=%q usage=%+v", text, usage)
}

func TestE2E_ToolCallWithItemID(t *testing.T) {
	base, key, model := e2eOpenAIConfig(t)
	client := &http.Client{Timeout: 60 * time.Second}
	var chunks []llm.StreamChunk
	err := Stream(context.Background(), client, Request{
		BaseURL: base, APIKey: key, ErrPrefix: "e2e",
		Options: llm.GenerateOptions{
			Model:    model,
			System:   "Use the tool when asked.",
			Messages: []llm.Message{llm.NewUserMessage("Get the weather for Paris. Call get_weather with city=Paris. Reply only via tool call.")},
			MaxTokens: 256,
			Tools: []llm.ToolSchema{{
				Name: "get_weather", Description: "Get current weather.",
				Parameters: mustJSONObj(t, `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
			}},
		},
		DefaultMaxTokens: 512,
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var finish *llm.StreamChunk
	var toolEnd *llm.StreamChunk
	for i := range chunks {
		switch chunks[i].Type {
		case llm.ChunkFinish:
			finish = &chunks[i]
		case llm.ChunkBlockEnd:
			if chunks[i].Block != nil && chunks[i].Block.Type == llm.BlockToolCall {
				toolEnd = &chunks[i]
			}
		}
	}
	if finish == nil {
		t.Fatalf("no finish chunk")
	}
	if finish.Reason != llm.FinishToolCalls {
		t.Fatalf("finish reason = %s, want %s (finish: %+v)", finish.Reason, llm.FinishToolCalls, finish)
	}
	if toolEnd == nil {
		t.Fatalf("no tool-call block-end emitted: %+v", chunks)
	}
	if toolEnd.Block.CallName != "get_weather" {
		t.Fatalf("CallName = %q", toolEnd.Block.CallName)
	}
	// CallID must be paired ${call_id}|${item.id} so multi-turn replay can
	// re-send the item id back as the wire `id` field.
	if toolEnd.Block.ItemID == "" {
		t.Fatalf("ItemID empty — multi-turn replay would lose the server pairing key")
	}
	if toolEnd.Block.CallID == "" || !contains(toolEnd.Block.CallID, "|") {
		t.Fatalf("CallID %q missing the call_id|item.id pairing", toolEnd.Block.CallID)
	}
	if toolEnd.Block.Arguments == "" || toolEnd.Block.Arguments[0] != '{' {
		t.Fatalf("Arguments = %q", toolEnd.Block.Arguments)
	}
	t.Logf("tool call: CallID=%s ItemID=%s name=%s args=%s",
		toolEnd.Block.CallID, toolEnd.Block.ItemID, toolEnd.Block.CallName, toolEnd.Block.Arguments)
}

func TestE2E_Reasoning(t *testing.T) {
	base, key, model := e2eOpenAIConfig(t)
	client := &http.Client{Timeout: 120 * time.Second}
	var chunks []llm.StreamChunk
	err := Stream(context.Background(), client, Request{
		BaseURL: base, APIKey: key, ErrPrefix: "e2e",
		Options: llm.GenerateOptions{
			Model:           model,
			System:          "You are a careful reasoner. Show your work.",
			Messages:        []llm.Message{llm.NewUserMessage("What is 17 * 23? Walk through it then give the final number.")},
			MaxTokens:       512,
			ReasoningEffort: "medium",
			SessionID:       "e2e-reasoning-1",
		},
		DefaultMaxTokens:       1024,
		DefaultReasoningEffort: "medium",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var (
		text           string
		reasoningText  string
		usage          *llm.TokenUsage
		finish         *llm.StreamChunk
		reasoningStart *llm.StreamChunk
		reasoningEnd   *llm.StreamChunk
		reasoningDelta int
		textDelta      int
	)
	for i := range chunks {
		switch chunks[i].Type {
		case llm.ChunkReasoningDelta:
			reasoningText += chunks[i].Text
			reasoningDelta++
			if reasoningStart == nil {
				reasoningStart = &chunks[i]
			}
		case llm.ChunkTextDelta:
			text += chunks[i].Text
			textDelta++
		case llm.ChunkBlockEnd:
			if chunks[i].Block != nil && chunks[i].Block.Type == llm.BlockReasoning {
				reasoningEnd = &chunks[i]
			}
		case llm.ChunkUsage:
			usage = chunks[i].Usage
		case llm.ChunkFinish:
			finish = &chunks[i]
		}
	}
	if finish == nil {
		t.Fatalf("no finish chunk")
	}
	if finish.Reason != llm.FinishStop {
		t.Fatalf("finish reason = %s, want %s (finish: %+v)", finish.Reason, llm.FinishStop, finish)
	}
	if reasoningDelta == 0 || reasoningText == "" {
		t.Logf("model %s emitted NO reasoning deltas (textDelta=%d text=%q) — model likely does not support reasoning_effort, but stream still succeeded", model, textDelta, text)
		t.Logf("all chunks: %+v", chunks)
		// Don't fail — surface the finding. The harness stream contract
		// still terminates correctly even without reasoning output.
		return
	}
	if reasoningStart == nil {
		t.Fatalf("reasoning deltas seen but no reasoning block-start: %+v", chunks)
	}
	if reasoningEnd == nil {
		t.Fatalf("reasoning deltas seen but no reasoning block-end: %+v", chunks)
	}
	if reasoningEnd.Block.Signature == "" {
		t.Fatalf("reasoning Signature empty — multi-turn replay would break (got block: %+v)", reasoningEnd.Block)
	}
	if text == "" {
		t.Fatalf("text empty (reasoning surfaced but no answer text)")
	}
	if usage == nil {
		t.Fatalf("usage missing")
	}
	if usage.ReasoningTokens == 0 {
		t.Logf("usage.ReasoningTokens=0 (model may report reasoning tokens under a different field): %+v", usage)
	}
	t.Logf("reasoning[%d deltas, %d chars] + text[%d deltas, %q] usage=%+v",
		reasoningDelta, len(reasoningText), textDelta, text, usage)
	t.Logf("reasoning block: type=%s index=%d sigLen=%d textLen=%d",
		reasoningEnd.Block.Type, reasoningEnd.Index,
		len(reasoningEnd.Block.Signature), len(reasoningEnd.Block.Text))
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func mustJSONObj(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
