package openaicompat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go-harness/llm/llm"
)

// Multi-turn reasoning passback regression.
//
// Wire shape rule (DeepSeek thinking_mode + openai-compatible
// chat/completions, mirrored from dsh
// packages/llm/llm-deepseek/src/serialize.ts:202-236):
//
//   - Every reasoning-carrying assistant message must serialize
//     `reasoning_content` on the wire.
//   - A null or missing reasoning_content on a thinking-mode multi-turn
//     request makes DeepSeek return HTTP 400
//     "The `reasoning_content` in the thinking mode must be passed back
//     to the API." A gateway re-encoding the conversation for another
//     vendor also needs the reasoning text (dsh serialize.ts:228-233).
//   - The wire field lives at `reasoning_content` (snake_case), same level
//     as `content` / `tool_calls`. It MUST NOT be folded into `content`
//     (text) — reasoning is a separate channel.
//
// Before fix: history's assistant message emits
//
//	{"role":"assistant","content":"<text>"}                            ← BUG
//
// After  fix:
//
//	{"role":"assistant","content":"<text>","reasoning_content":"<r>"}   ← OK
//
// Repro path that surfaced this in real sessions: user types "reminder
// me..." while the previous assistant-message is still streaming; the
// reminder is enqueued in `a.inbox`; once the current turn finishes, the
// next turn drains the inbox, claims the new user message, calls
// mapMessages on the full history (which now includes the prior
// assistant message with a reasoning block), and ships the body to
// DeepSeek. The body silently omits reasoning_content → 400.
func TestStream_HistoryReasoningPassbackOnTheWire(t *testing.T) {
	type captured struct {
		Body  map[string]any
		Match bool
	}
	capt := &captured{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capt.Body)
		capt.Match = true
		w.Header().Set("Content-Type", "text/event-stream")
		// Minimal SSE — we only care about the request body in this
		// test; the response is just enough to make Stream return
		// cleanly so the caller can inspect capt.Body.
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	history := []llm.Message{
		llm.NewUserMessage("File count by type in workspace"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.NewReasoningBlock("let me think about file types"),
				llm.NewTextBlock("I will scan the workspace"),
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
		llm.NewUserMessage("remind me to send the summary email"),
	}

	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:           "deepseek-reasoner",
			ReasoningEffort: "high",
			Messages:        history,
		},
		ErrPrefix: "test",
	}, func(llm.StreamChunk) error { return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	if !capt.Match {
		t.Fatal("server never captured a request body")
	}

	msgsAny, _ := capt.Body["messages"].([]any)
	if len(msgsAny) != 3 {
		t.Fatalf("want 3 messages, got %d (body=%v)", len(msgsAny), capt.Body)
	}

	asm, _ := msgsAny[1].(map[string]any)
	if asm["role"] != "assistant" {
		t.Fatalf("messages[1] not assistant: %v", asm)
	}
	if asm["content"] != "I will scan the workspace" {
		t.Errorf("assistant content wrong: %v", asm["content"])
	}

	// The bug: reasoning_content is silently dropped.
	if rc, _ := asm["reasoning_content"].(string); !strings.Contains(rc, "let me think about file types") {
		t.Errorf("BUG: assistant reasoning_content missing in wire body — DeepSeek will reject next turn with HTTP 400 'reasoning_content must be passed back'. got asm=%v", asm)
	}
}

// Companion: tool-call + reasoning passback. The official DeepSeek
// thinking_mode guide requires passback specifically on tool-call turns
// (dsh serialize.spec.ts:119-138). Reasoning text must not fold into
// content — the live API also rejects null/no-tool_calls with content:
// null (dsh serialize.ts:217-227), so we must emit "" for the text slot.
func TestStream_HistoryReasoningWithToolCallPassback(t *testing.T) {
	type captured struct {
		Body map[string]any
	}
	capt := &captured{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capt.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	history := []llm.Message{
		llm.NewUserMessage("add todo: buy milk"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.NewReasoningBlock("I should call todo.add"),
				llm.NewTextBlock(""),
				{Type: llm.BlockToolCall, CallID: "c1", CallName: "todo.add", Arguments: `{"text":"buy milk"}`},
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
		llm.NewToolResultMessage("c1", []llm.ContentBlock{llm.NewTextBlock("ok")}, false),
	}

	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "deepseek-reasoner",
			Messages: history,
		},
		ErrPrefix: "test",
	}, func(llm.StreamChunk) error { return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	msgsAny, _ := capt.Body["messages"].([]any)
	if len(msgsAny) < 2 {
		t.Fatalf("want ≥2 messages, got %d (body=%v)", len(msgsAny), capt.Body)
	}
	asm, _ := msgsAny[1].(map[string]any)
	if asm["role"] != "assistant" {
		t.Fatalf("messages[1] not assistant: %v", asm)
	}
	if rc, _ := asm["reasoning_content"].(string); !strings.Contains(rc, "I should call todo.add") {
		t.Errorf("BUG: reasoning_content missing on tool-call turn: %v", asm)
	}
	// content must be "" (NOT null) so the live API doesn't 400.
	if asm["content"] != "" {
		t.Errorf("content must be \"\" on tool-call+reasoning turn, got %T %v", asm["content"], asm["content"])
	}
	if tcAny, _ := asm["tool_calls"].([]any); len(tcAny) != 1 {
		t.Errorf("tool_calls missing on tool-call turn: %v", asm)
	}
}

// Companion: reasoning-only assistant (model answered entirely in
// thinking channel). dsh serialize.ts:217-227 — content MUST be "" (NEVER
// null) and reasoning_content MUST be set; otherwise the live API
// rejects with 400 ("content or tool_calls must be set"). The empty
// reasoning_text+no_tool_calls shape is exactly the case where silent
// drops of reasoning_content + null content combine to brick every
// later turn of the session.
func TestStream_HistoryReasoningOnlyTurn(t *testing.T) {
	type captured struct {
		Body map[string]any
	}
	capt := &captured{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capt.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	history := []llm.Message{
		llm.NewUserMessage("greet me in Chinese"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.NewReasoningBlock("你好！有什么我可以帮你的吗？"),
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
		llm.NewUserMessage("now list files"),
	}

	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "deepseek-flash",
			Messages: history,
		},
		ErrPrefix: "test",
	}, func(llm.StreamChunk) error { return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	msgsAny, _ := capt.Body["messages"].([]any)
	asm, _ := msgsAny[1].(map[string]any)
	if asm["content"] != "" {
		t.Errorf("reasoning-only content must be \"\", got %T %v", asm["content"], asm["content"])
	}
	if rc, _ := asm["reasoning_content"].(string); !strings.Contains(rc, "你好") {
		t.Errorf("reasoning-only turn missing reasoning_content: %v", asm)
	}
}

// Negative control: an assistant message with NO reasoning block must
// NOT emit a reasoning_content field at all. omitempty on the wire
// struct ensures we don't grow the wire shape for non-thinking turns
// (which would break a strict fold on the FE side and waste bytes).
func TestStream_NoReasoningBlock_NoReasoningContentOnWire(t *testing.T) {
	type captured struct {
		Body map[string]any
	}
	capt := &captured{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capt.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	history := []llm.Message{
		llm.NewUserMessage("hi"),
		{
			ID:   "a1",
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.NewTextBlock("hello back"),
			},
			Source: llm.Source{Kind: llm.SourceModel},
		},
	}

	if err := Stream(context.Background(), &http.Client{Timeout: 5 * time.Second}, Request{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Options: llm.GenerateOptions{
			Model:    "m",
			Messages: history,
		},
		ErrPrefix: "test",
	}, func(llm.StreamChunk) error { return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}

	msgsAny, _ := capt.Body["messages"].([]any)
	asm, _ := msgsAny[1].(map[string]any)
	if _, present := asm["reasoning_content"]; present {
		t.Errorf("reasoning_content must be omitted when assistant has no reasoning block (omitempty), got asm=%v", asm)
	}
}
