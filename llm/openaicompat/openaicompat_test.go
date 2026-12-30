package openaicompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go-harness/llm/llm"
)

const sseBody = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"你好"}}]}

data: {"choices":[{"index":0,"delta":{"reasoning_content":"think"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"todo.add","arguments":"{\"text\":"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_cache_hit_tokens":40,"prompt_cache_miss_tokens":10}}

data: [DONE]

`

func TestStreamHappyPath(t *testing.T) {
	var gotReq chatRequest
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseBody))
	}))
	defer srv.Close()

	var chunks []llm.StreamChunk
	err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "some-model",
			System:   "you are helpful",
			Messages: []llm.Message{llm.NewUserMessage("帮我加待办")},
			Tools:    []llm.ToolSchema{{Name: "todo.add", Description: "add a todo", Parameters: map[string]any{"type": "object"}}},
		},
		ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { chunks = append(chunks, c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	if gotAuth != "Bearer sk-test" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotReq.Model != "some-model" || !gotReq.Stream {
		t.Fatalf("request: %+v", gotReq)
	}
	if len(gotReq.Messages) != 2 || gotReq.Messages[0].Role != "system" || gotReq.Messages[0].Content != "you are helpful" {
		t.Fatalf("system slot: %+v", gotReq.Messages)
	}
	if len(gotReq.Tools) != 1 || gotReq.Tools[0].Function.Name != "todo_add" {
		t.Fatalf("tool wire name: %+v", gotReq.Tools)
	}

	var kinds []string
	for _, c := range chunks {
		kinds = append(kinds, c.Type)
	}
	want := []string{
		llm.ChunkBlockStart, llm.ChunkTextDelta,
		llm.ChunkBlockStart, llm.ChunkReasoningDelta,
		llm.ChunkToolCallDelta, llm.ChunkToolCallDelta,
		llm.ChunkUsage,
		llm.ChunkBlockEnd, llm.ChunkBlockEnd, llm.ChunkBlockEnd,
		llm.ChunkFinish,
	}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("chunk kinds: %v\nwant %v", kinds, want)
	}
	last := chunks[len(chunks)-1]
	if last.Reason != llm.FinishToolCalls {
		t.Fatalf("terminal: %+v", last)
	}
	if u := chunks[6].Usage; u.InputTokens != 50 || u.CacheReadTokens != 40 || u.CacheWriteTokens != 10 || u.OutputTokens != 20 {
		t.Fatalf("usage: %+v", u)
	}
	var toolBlock *llm.ContentBlock
	for _, c := range chunks {
		if c.Type == llm.ChunkBlockEnd && c.Block != nil && c.Block.Type == llm.BlockToolCall {
			toolBlock = c.Block
		}
	}
	if toolBlock == nil || toolBlock.CallName != "todo.add" || toolBlock.Arguments != `{"text":"x"}` {
		t.Fatalf("tool block: %+v", toolBlock)
	}
	// Wire-shape guard: no two tool-call-delta chunks of distinct callIds may
	// share an Index. Sharing one would overwrite the FE reducer's
	// blocks[chunk.index] entry and trip the assembler "withdrew materialized
	// target" throw. Accumulation under the same CallID is allowed (different
	// deltas of the same call naturally share an index).
	idxToCall := map[int]string{}
	for _, c := range chunks {
		if c.Type != llm.ChunkToolCallDelta {
			continue
		}
		if prev, ok := idxToCall[c.Index]; ok && prev != c.CallID {
			t.Errorf("tool-call-delta Index=%d shared by callIDs %q and %q", c.Index, prev, c.CallID)
		}
		idxToCall[c.Index] = c.CallID
	}
}

func TestMapMessagesToolResult(t *testing.T) {
	msgs := []llm.Message{
		llm.NewUserMessage("hi"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				{Type: llm.BlockText, Text: "ok"},
				{Type: llm.BlockToolCall, CallID: "c1", CallName: "todo.add", Arguments: `{}`},
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
		llm.NewToolResultMessage("c1", []llm.ContentBlock{llm.NewTextBlock("done")}, false),
	}
	wire, err := mapMessages(msgs, "sys", nil, true)
	if err != nil {
		t.Fatalf("mapMessages: %v", err)
	}
	if len(wire) != 4 {
		t.Fatalf("got %d wire messages", len(wire))
	}
	if wire[0].Role != llm.RoleSystem || wire[0].Content != "sys" {
		t.Fatalf("system: %+v", wire[0])
	}
	if wire[2].Role != llm.RoleAssistant || len(wire[2].ToolCalls) != 1 || wire[2].ToolCalls[0].ID != "c1" {
		t.Fatalf("assistant tool calls: %+v", wire[2])
	}
	if wire[3].Role != "tool" || wire[3].ToolCallID != "c1" || wire[3].Content != "done" {
		t.Fatalf("tool result: %+v", wire[3])
	}
}

func TestStreamHTTPErrorClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1.5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`slow down`))
	}))
	defer srv.Close()

	err := Stream(context.Background(), http.DefaultClient, Request{
		BaseURL: srv.URL, APIKey: "k",
		Options:   llm.GenerateOptions{Model: "m"},
		ErrPrefix: "test",
	}, func(llm.StreamChunk) error { return nil })
	le, ok := llm.AsLlmError(err)
	if !ok || le.Failure.Code != llm.CodeRateLimit || le.Failure.ProviderRetryAfterMs != 1500 {
		t.Fatalf("err = %v; want RATE_LIMIT + 1500ms", err)
	}
}

// reasoning_effort 出网形状：Options 优先于 Default，两者的 "off" 都表示
// 省略字段。旧实现只在 Default 分支认这个哨兵，Options 里的 "off" 被原样
// 发出去——DeepSeek 端点对未知 variant 直接 400，等于把「关推理」这个选项
// 变成了每次请求必失败。
func TestReasoningEffortOnTheWire(t *testing.T) {
	cases := []struct {
		name            string
		option, deflt   string
		wantSent        string
		wantFieldAbsent bool
	}{
		{name: "option wins", option: "medium", deflt: "high", wantSent: "medium"},
		{name: "default applies", option: "", deflt: "high", wantSent: "high"},
		{name: "option off omits", option: "off", deflt: "high", wantFieldAbsent: true},
		{name: "default off omits", option: "", deflt: "off", wantFieldAbsent: true},
		{name: "neither set omits", option: "", deflt: "", wantFieldAbsent: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer srv.Close()
			err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
				BaseURL: srv.URL,
				APIKey:  "sk-test",
				Options: llm.GenerateOptions{
					Model:           "m",
					ReasoningEffort: c.option,
					Messages:        []llm.Message{llm.NewUserMessage("hi")},
				},
				DefaultReasoningEffort: c.deflt,
			}, func(llm.StreamChunk) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			got, present := body["reasoning_effort"]
			if c.wantFieldAbsent {
				if present {
					t.Fatalf("reasoning_effort must be omitted, got %#v", got)
				}
				return
			}
			if got != c.wantSent {
				t.Fatalf("reasoning_effort = %#v, want %q", got, c.wantSent)
			}
		})
	}
}

// TestStream_ThinkingFormat_DeepSeek_OmitsReasoningField locks the per-route
// compat.thinkingFormat switch: a deepseek route never emits
// `reasoning_effort`, even when the route's defaultReasoning is non-empty
// (DeepSeek's chat/completions endpoint refuses the field with a 400).
func TestStream_ThinkingFormat_DeepSeek_OmitsReasoningField(t *testing.T) {
	var gotReq chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL, APIKey: "sk-test",
		Options:                llm.GenerateOptions{Model: "deepseek-reasoner"},
		DefaultReasoningEffort: "high",
		ThinkingFormat:         "deepseek",
		ErrPrefix:              "test",
	}, func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if gotReq.ReasoningEffort != "" {
		t.Fatalf("ReasoningEffort = %q, want empty for ThinkingFormat=deepseek", gotReq.ReasoningEffort)
	}
}

// TestStream_MaxTokensField_MaxCompletion switches the wire field name to
// the OpenAI 2024+ o-series spelling; the legacy field must be absent so
// endpoints that accept only one form don't see both and reject.
func TestStream_MaxTokensField_MaxCompletion(t *testing.T) {
	var gotReq chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL, APIKey: "sk-test",
		Options:        llm.GenerateOptions{Model: "o3", MaxTokens: 4096},
		MaxTokensField: "max_completion_tokens",
		ErrPrefix:      "test",
	}, func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if gotReq.MaxCompletionTokens != 4096 {
		t.Fatalf("MaxCompletionTokens = %d, want 4096", gotReq.MaxCompletionTokens)
	}
	if gotReq.MaxTokens != 0 {
		t.Fatalf("MaxTokens = %d, want 0 (the legacy field must be absent when MaxTokensField is set)", gotReq.MaxTokens)
	}
}

// TestStream_SkipReasoningContentPassback_True_DropsPassback mirrors
// the memory go-harness-deepseek-reasoning-passback-2026-09-16 path
// but proves the OFF switch works: a route that explicitly opts out
// (SkipReasoningContentPassback=true) drops the field from the
// outgoing wire even when the conversation history carries reasoning
// blocks.
func TestStream_SkipReasoningContentPassback_True_DropsPassback(t *testing.T) {
	var gotReq chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL, APIKey: "sk-test",
		Options: llm.GenerateOptions{
			Model: "openai-gpt",
			Messages: []llm.Message{
				llm.NewUserMessage("first"),
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					{Type: llm.BlockReasoning, Text: "thought that should NOT pass back when opt-out"},
					{Type: llm.BlockText, Text: "ok"},
				}},
				llm.NewUserMessage("second"),
			},
		},
		SkipReasoningContentPassback: true,
		ErrPrefix:                    "test",
	}, func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for i, m := range gotReq.Messages {
		if m.Role == "assistant" && m.ReasoningContent != "" {
			t.Fatalf("messages[%d] ReasoningContent = %q, want empty when SkipReasoningContentPassback=true", i, m.ReasoningContent)
		}
	}
}
