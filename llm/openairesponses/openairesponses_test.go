package openairesponses

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

// runWithScript drives Stream against a fixture handler and returns chunks.
func runWithScript(t *testing.T, handler http.HandlerFunc, opts llm.GenerateOptions) (chunks []llm.StreamChunk, authHeader, body string) {
	t.Helper()
	var captured strings.Builder
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		buf, _ := io.ReadAll(r.Body)
		captured.Write(buf)
		w.Header().Set("Content-Type", "text/event-stream")
		handler(w, r)
	}))
	defer srv.Close()
	err := Stream(context.Background(), srv.Client(), Request{
		BaseURL:   srv.URL,
		APIKey:    "sk-test",
		Options:   opts,
		ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return chunks, auth, captured.String()
}

// streamBody runs Stream against a handler that only writes the SSE
// response body, capturing the request body via a parallel channel.
func streamBody(t *testing.T, sseBody string, opts llm.GenerateOptions) (chunks []llm.StreamChunk, body string) {
	t.Helper()
	var captured strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		captured.Write(buf)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseBody))
	}))
	defer srv.Close()
	err := Stream(context.Background(), srv.Client(), Request{
		BaseURL: srv.URL, APIKey: "k",
		Options: opts, ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return chunks, captured.String()
}

func TestStreamTextPath(t *testing.T) {
	script := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"Hello\"}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\" world\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hello world\"}]}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n" +
		"data: [DONE]\n\n"
	chunks, body := streamBody(t, script, llm.GenerateOptions{Model: "gpt-5", SessionID: "sess-1"})
	// prompt_cache_key must carry the session id verbatim.
	var req map[string]any
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal request body: %v\n%s", err, body)
	}
	if req["prompt_cache_key"] != "sess-1" {
		t.Fatalf("prompt_cache_key = %v", req["prompt_cache_key"])
	}
	if req["model"] != "gpt-5" || req["stream"] != true || req["store"] != false {
		t.Fatalf("request shape wrong: %v", req)
	}
	// Chunk sequence: block-start(text), text-delta x2, block-end(text),
	// usage, finish.
	if len(chunks) < 6 {
		t.Fatalf("too few chunks: %d: %+v", len(chunks), chunks)
	}
	if chunks[0].Type != llm.ChunkBlockStart || chunks[0].BlockType != llm.BlockText || chunks[0].Index != 0 {
		t.Fatalf("chunk[0] = %+v", chunks[0])
	}
	if chunks[1].Type != llm.ChunkTextDelta || chunks[1].Text != "Hello" {
		t.Fatalf("chunk[1] = %+v", chunks[1])
	}
	if chunks[2].Type != llm.ChunkTextDelta || chunks[2].Text != " world" {
		t.Fatalf("chunk[2] = %+v", chunks[2])
	}
	if chunks[3].Type != llm.ChunkBlockEnd || chunks[3].Block == nil || chunks[3].Block.Text != "Hello world" {
		t.Fatalf("chunk[3] = %+v", chunks[3])
	}
	if chunks[4].Type != llm.ChunkUsage || chunks[4].Usage == nil || chunks[4].Usage.InputTokens != 10 || chunks[4].Usage.OutputTokens != 2 {
		t.Fatalf("chunk[4] = %+v", chunks[4])
	}
	if chunks[5].Type != llm.ChunkFinish || chunks[5].Reason != llm.FinishStop {
		t.Fatalf("chunk[5] = %+v", chunks[5])
	}
}

func TestStreamToolCallWithItemID(t *testing.T) {
	script := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_abc\",\"call_id\":\"call_xyz\",\"name\":\"list_dir\",\"arguments\":\"\"}}\n\n" +
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"delta\":\"{\\\"path\\\":\"}\n\n" +
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"delta\":\"\\\"/tmp\\\"}\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_abc\",\"call_id\":\"call_xyz\",\"name\":\"list_dir\",\"arguments\":\"{\\\"path\\\":\\\"/tmp\\\"}\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":5,\"output_tokens\":5,\"total_tokens\":10}}}\n\n" +
		"data: [DONE]\n\n"
	chunks, _ := streamBody(t, script, llm.GenerateOptions{Model: "gpt-5"})
	// Find the tool-call block-end.
	var endChunk *llm.StreamChunk
	for i := range chunks {
		if chunks[i].Type == llm.ChunkBlockEnd && chunks[i].Block != nil && chunks[i].Block.Type == llm.BlockToolCall {
			endChunk = &chunks[i]
		}
	}
	if endChunk == nil {
		t.Fatalf("no tool-call block-end chunk: %+v", chunks)
	}
	if endChunk.Block.CallID != "call_xyz|fc_abc" {
		t.Fatalf("CallID = %q (want call_xyz|fc_abc)", endChunk.Block.CallID)
	}
	if endChunk.Block.ItemID != "fc_abc" {
		t.Fatalf("ItemID = %q (want fc_abc)", endChunk.Block.ItemID)
	}
	if endChunk.Block.CallName != "list_dir" {
		t.Fatalf("CallName = %q", endChunk.Block.CallName)
	}
	if endChunk.Block.Arguments != `{"path":"/tmp"}` {
		t.Fatalf("Arguments = %q", endChunk.Block.Arguments)
	}
	// Finish reason must be tool-calls because the response completed with
	// a tool-call item present (dsh openai-responses-shared.js:470).
	if last := chunks[len(chunks)-1]; last.Type != llm.ChunkFinish || last.Reason != llm.FinishToolCalls {
		t.Fatalf("terminal = %+v", last)
	}
}

func TestStreamReasoningWithSignature(t *testing.T) {
	script := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_42\"}}\n\n" +
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"output_index\":0,\"delta\":\"Step 1\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_42\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"Step 1\"}]}}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":1,\"delta\":\"OK\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":8,\"output_tokens\":4,\"total_tokens\":12,\"output_tokens_details\":{\"reasoning_tokens\":2}}}}\n\n" +
		"data: [DONE]\n\n"
	chunks, _ := streamBody(t, script, llm.GenerateOptions{Model: "o3"})
	var reasonEnd *llm.StreamChunk
	for i := range chunks {
		if chunks[i].Type == llm.ChunkBlockEnd && chunks[i].Block != nil && chunks[i].Block.Type == llm.BlockReasoning {
			reasonEnd = &chunks[i]
		}
	}
	if reasonEnd == nil {
		t.Fatalf("no reasoning block-end chunk: %+v", chunks)
	}
	if reasonEnd.Block.Text != "Step 1" {
		t.Fatalf("reasoning text = %q", reasonEnd.Block.Text)
	}
	if reasonEnd.Block.Signature == "" {
		t.Fatalf("reasoning signature missing — multi-turn replay would break")
	}
	// Usage must surface reasoning tokens.
	var usageChunk *llm.StreamChunk
	for i := range chunks {
		if chunks[i].Type == llm.ChunkUsage {
			usageChunk = &chunks[i]
		}
	}
	if usageChunk == nil || usageChunk.Usage.ReasoningTokens != 2 {
		t.Fatalf("usage = %+v", usageChunk)
	}
}

func TestStreamIncompleteMaxTokens(t *testing.T) {
	script := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"partial\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"input_tokens\":3,\"output_tokens\":16,\"total_tokens\":19}}}\n\n" +
		"data: [DONE]\n\n"
	chunks, _ := streamBody(t, script, llm.GenerateOptions{Model: "gpt-5"})
	if last := chunks[len(chunks)-1]; last.Type != llm.ChunkFinish || last.Reason != llm.FinishMaxTokens {
		t.Fatalf("terminal = %+v", last)
	}
}

func TestStreamRequestBodyShape(t *testing.T) {
	_, body := streamBody(t, "data: [DONE]\n\n", llm.GenerateOptions{
		Model:    "gpt-5",
		System:   "sys-prompt",
		Messages: []llm.Message{llm.NewUserMessage("hi")},
		Tools: []llm.ToolSchema{{
			Name: "list_dir", Description: "list",
			Parameters: mustJSON(t, `{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		ReasoningEffort: "high",
		MaxTokens:       8, // below the 16 floor; should be clamped to 16
	})
	var req map[string]any
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("body unmarshal: %v\n%s", err, body)
	}
	if got := req["max_output_tokens"]; got != float64(16) {
		t.Fatalf("max_output_tokens floor not enforced: %v", got)
	}
	if _, ok := req["reasoning"]; !ok {
		t.Fatalf("reasoning missing: %v", req)
	}
	include, ok := req["include"].([]any)
	if !ok || len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Fatalf("include = %v", req["include"])
	}
	input, ok := req["input"].([]any)
	if !ok || len(input) < 2 {
		t.Fatalf("input shape: %v", req["input"])
	}
	tools, ok := req["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %v", req["tools"])
	}
}

func TestStreamReasoningEffortOffOmitsField(t *testing.T) {
	_, body := streamBody(t, "data: [DONE]\n\n", llm.GenerateOptions{Model: "gpt-5", ReasoningEffort: EffortOff})
	if strings.Contains(body, `"reasoning"`) {
		t.Fatalf("'off' effort leaked onto the wire: %s", body)
	}
}

// TestStream_SkipMaxOutputTokens_True_OmitsField locks the per-route
// compat.supportsMaxOutputTokens switch (inverted to SkipMaxOutputTokens
// for Go's bool zero-value parity): a route that opts out (Azure
// Responses, some Codex mirrors) must not emit max_output_tokens even
// when DefaultMaxTokens is set — the endpoint would reject it.
func TestStream_SkipMaxOutputTokens_True_OmitsField(t *testing.T) {
	var captured strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		captured.Write(buf)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	var chunks []llm.StreamChunk
	err := Stream(context.Background(), srv.Client(), Request{
		BaseURL: srv.URL, APIKey: "k",
		Options:             llm.GenerateOptions{Model: "gpt-5", MaxTokens: 64},
		DefaultMaxTokens:    128,
		SkipMaxOutputTokens: true,
		ErrPrefix:           "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	body := captured.String()
	if strings.Contains(body, "max_output_tokens") {
		t.Fatalf("max_output_tokens leaked onto wire when SkipMaxOutputTokens=true: %s", body)
	}
}

// TestStream_SkipMaxOutputTokens_False_EmitsField confirms the default
// (false) behavior is preserved when the field is left unset.
func TestStream_SkipMaxOutputTokens_False_EmitsField(t *testing.T) {
	var captured strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		captured.Write(buf)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	err := Stream(context.Background(), srv.Client(), Request{
		BaseURL: srv.URL, APIKey: "k",
		Options:          llm.GenerateOptions{Model: "gpt-5", MaxTokens: 64},
		DefaultMaxTokens: 128,
		ErrPrefix:        "test",
	}, func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	body := captured.String()
	if !strings.Contains(body, `"max_output_tokens":64`) {
		t.Fatalf("max_output_tokens missing when SkipMaxOutputTokens=false (default): %s", body)
	}
}

func TestStream401MapsToAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":"bad key"}`))
	}))
	defer srv.Close()
	err := Stream(context.Background(), srv.Client(), Request{
		BaseURL: srv.URL, APIKey: "bad",
		Options: llm.GenerateOptions{Model: "gpt-5"},
	}, func(llm.StreamChunk) error { return nil })
	le, ok := llm.AsLlmError(err)
	if !ok {
		t.Fatalf("expected LlmError, got %v", err)
	}
	if le.Failure.Status != 401 || le.Failure.Code != llm.CodeAuth {
		t.Fatalf("failure = %+v", le.Failure)
	}
}

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
