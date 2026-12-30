package anthropicmessages

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go-harness/llm/llm"
)

// Reproduces the production bug: LLM Agent session has streamed a text
// preamble + tool_use, and BlockAssembler used to emit an extra empty
// text block in front of the tool-call. This test drives Stream through
// the assembler and asserts no empty text block leaks through.
func TestStream_NoZombieTextBlockBeforeToolUse(t *testing.T) {
	script := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":12}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'll search."}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c1","name":"web_search","input":{}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":1}"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":1}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(script))
	}))
	defer srv.Close()

	assembler := llm.NewBlockAssembler()
	err := Stream(context.Background(), srv.Client(), Request{
		BaseURL: srv.URL, APIKey: "sk-test",
		Options: llm.GenerateOptions{
			Model:    "MiniMax-M3",
			Messages: []llm.Message{llm.NewUserMessage("hi")},
		},
		DefaultMaxTokens: 1024, ErrPrefix: "test",
	}, func(c llm.StreamChunk) error { assembler.Add(c); return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	blocks := assembler.Blocks()
	t.Logf("got %d blocks:", len(blocks))
	for i, b := range blocks {
		t.Logf("  [%d] type=%s text=%q name=%s args=%q", i, b.Type, b.Text, b.CallName, b.Arguments)
	}
	if len(blocks) != 2 {
		t.Fatalf("want 2 blocks (text + tool-use), got %d — zombie text block leaked", len(blocks))
	}
	if blocks[0].Type != llm.BlockText || blocks[0].Text != "I'll search." {
		t.Errorf("block[0] = %+v, want text 'I'll search.'", blocks[0])
	}
	if blocks[1].Type != llm.BlockToolCall || blocks[1].CallName != "web_search" {
		t.Errorf("block[1] = %+v, want tool-call web_search", blocks[1])
	}
}
