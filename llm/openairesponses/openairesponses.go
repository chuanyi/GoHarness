// Package openairesponses streams OpenAI's /v1/responses wire protocol into
// the harness StreamChunk vocabulary (Go port of @earendil-works/pi-ai
// api/openai-responses.js + openai-responses-shared.js).
//
// Wire shape:
//   - POST {baseURL}/responses with `stream: true`
//   - Body: { model, input, max_output_tokens, tools, reasoning, ... }
//     (note `input` not `messages`, and `max_output_tokens` not `max_tokens`)
//   - SSE frames carry an `event:` line. The events that drive chunk
//     dispatch are response.created / response.output_item.added /
//     response.{output_text,reasoning_summary_text,function_call_arguments}.delta
//     / response.output_item.done / response.completed.
//
// Status mapping (response.completed):
//
//	status=completed                              -> stop
//	status=completed AND any toolCall block seen  -> tool-calls
//	status=incomplete, reason=max_output_tokens   -> max-tokens
//	status=incomplete, reason=content_filter      -> error
//	anything else                                 -> error
//
// Usage: built by llm-pi-ai's adapter switch when routeConfig.api is
// "openai-responses".
package openairesponses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
	"go-harness/util/sse"
)

// MinOutputTokens is the OpenAI Responses floor for max_output_tokens
// (https://github.com/earendil-works/pi/issues/6265).
const MinOutputTokens = 16

// Request is one streamed Responses call.
type Request struct {
	// BaseURL is the route endpoint; "/responses" is appended.
	BaseURL string
	// APIKey is the resolved bearer token; empty is a caller error.
	APIKey string
	// Headers are extra request headers; Authorization, Content-Type, Accept
	// are always set here and win.
	Headers map[string]string
	// Options is the assembled model request.
	Options llm.GenerateOptions
	// DefaultMaxTokens caps output when Options.MaxTokens is unset (<= 0).
	DefaultMaxTokens int
	// DefaultReasoningEffort is applied when Options.ReasoningEffort is empty.
	// "off" (the harness sentinel) is omitted from the wire entirely.
	DefaultReasoningEffort string
	// SessionID stamps prompt_cache_key + x-client-request-id. Empty
	// disables cache headers.
	SessionID string
	// CacheRetention is "short" (default 5m), "long" (24h), or "none"
	// (disable). Mirrors dsh PI_CACHE_RETENTION.
	CacheRetention string
	// SkipMaxOutputTokens, when true, omits max_output_tokens from the
	// request body. Default false (dsh parity — OpenAI Responses always
	// emits the field). Set true on routes that point at endpoints
	// refusing the field (Azure Responses, some Codex mirrors) via
	// route.compat.supportsMaxOutputTokens=false.
	// Mirrors dsh compat.supportsMaxOutputTokens (inverted for Go's
	// bool zero-value semantics: false-default rather than true-default).
	SkipMaxOutputTokens bool
	// ErrPrefix labels errors (e.g. "llm-pi-ai: openai-responses").
	ErrPrefix string
}

// EffortOff is the harness-internal reasoning-effort sentinel meaning
// "do not reason". Never sent on the wire.
const EffortOff = "off"

// Stream runs one streamed Responses call and yields StreamChunks. Every
// successful stream ends with a terminal finish chunk; a transport or
// provider failure returns an *llm.LlmError the runtime normalizes.
func Stream(ctx context.Context, client *http.Client, r Request, yield func(llm.StreamChunk) error) error {
	prefix := r.ErrPrefix
	if prefix == "" {
		prefix = "openai-responses"
	}
	body, err := buildRequest(r)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(r.BaseURL, "/")+"/responses", bytes.NewReader(raw))
	if err != nil {
		return llm.NewLlmError(llm.CodeInvalidRequest, prefix+" API 地址格式错误，请检查协议和主机名")
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.APIKey)
	req.Header.Set("Accept", "text/event-stream")

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return llm.TransportFailure(prefix, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if err := llm.CheckResponse(prefix, resp); err != nil {
		return err
	}

	return parseStream(prefix, resp.Body, yield)
}

// --- request building ----------------------------------------------------

func buildRequest(r Request) (map[string]any, error) {
	maxTokens := r.Options.MaxTokens
	if maxTokens <= 0 {
		maxTokens = r.DefaultMaxTokens
	}
	if maxTokens > 0 && maxTokens < MinOutputTokens {
		maxTokens = MinOutputTokens
	}
	input, err := mapInput(r.Options.Messages, r.Options.System, r.Options.ResolveImage)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":  r.Options.Model,
		"input":  input,
		"stream": true,
		"store":  false,
	}
	if maxTokens > 0 && !r.SkipMaxOutputTokens {
		body["max_output_tokens"] = maxTokens
	}
	if r.Options.Temperature != nil {
		body["temperature"] = *r.Options.Temperature
	}
	if tools := mapTools(r.Options.Tools); len(tools) > 0 {
		body["tools"] = tools
	}
	effort := r.Options.ReasoningEffort
	if effort == "" {
		effort = r.DefaultReasoningEffort
	}
	if effort != "" && effort != EffortOff {
		body["reasoning"] = map[string]any{
			"effort":  effort,
			"summary": "auto",
		}
		// Reasoning blocks must come back with their encrypted_content so
		// multi-turn replay is stateless. dsh openai-responses.js:247.
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	sessionID := r.SessionID
	if sessionID == "" {
		sessionID = r.Options.SessionID
	}
	if sessionID != "" {
		body["prompt_cache_key"] = sessionID
		if r.CacheRetention == "long" {
			body["prompt_cache_retention"] = "24h"
		}
	}
	return body, nil
}

// mapInput converts harness messages to the Responses `input` items array.
//
// The Responses wire separates user/assistant/tool-result into distinct item
// types (not role-keyed messages); tool calls become `function_call` items
// that carry both the user-stable `call_id` and the server's `item.id` so
// the next request can pair function_call_output back to the right tool.
func mapInput(messages []llm.Message, system string, resolveImage func(string) ([]byte, string, error)) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(messages)+1)
	if system != "" {
		out = append(out, map[string]any{
			"role":    "system",
			"content": system,
		})
	}
	for _, m := range messages {
		if m.IsToolResult() {
			// tool result → function_call_output item
			callID, content, _ := m.ToolResult()
			output, err := toolResultOutput(content, resolveImage)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{
				"type":    "function_call_output",
				"call_id": callIDFromToolCallID(callID),
				"output":  output,
			})
			continue
		}
		switch m.Role {
		case llm.RoleUser:
			// plain user message
			if len(m.Content) == 0 {
				continue
			}
			blocks, err := buildUserInputBlocks(m.Content, resolveImage)
			if err != nil {
				return nil, err
			}
			if len(blocks) == 0 {
				continue
			}
			out = append(out, map[string]any{"role": "user", "content": blocks})
		case llm.RoleAssistant:
			for _, b := range m.Content {
				switch b.Type {
				case llm.BlockText:
					out = append(out, map[string]any{
						"type": "message",
						"role": "assistant",
						"content": []map[string]any{{
							"type": "output_text",
							"text": b.Text,
						}},
						"status": "completed",
					})
				case llm.BlockReasoning:
					if b.Signature != "" {
						// Replay the prior reasoning item verbatim so the
						// server can continue the reasoning chain.
						var item map[string]any
						if err := json.Unmarshal([]byte(b.Signature), &item); err == nil {
							out = append(out, item)
						}
					}
				case llm.BlockToolCall:
					args := b.Arguments
					if args == "" {
						args = "{}"
					}
					item := map[string]any{
						"type":      "function_call",
						"call_id":   callIDFromToolCallID(b.CallID),
						"name":      b.CallName,
						"arguments": args,
					}
					if b.ItemID != "" {
						item["id"] = b.ItemID
					}
					out = append(out, item)
				}
			}
		}
	}
	return out, nil
}

// toolResultOutput is pi-ai convertToolResultOutput: a string unless the
// result carries images (and a resolver), then input_text + input_image
// items.
func toolResultOutput(content []llm.ContentBlock, resolveImage func(string) ([]byte, string, error)) (any, error) {
	var texts []string
	var images []llm.ContentBlock
	for _, b := range content {
		switch b.Type {
		case llm.BlockText:
			texts = append(texts, b.Text)
		case llm.BlockImage:
			images = append(images, b)
		}
	}
	text := strings.Join(texts, "\n")
	if len(images) == 0 || resolveImage == nil {
		if text == "" && len(images) > 0 {
			return "(see attached image)", nil
		}
		return text, nil
	}
	var blocks []llm.ContentBlock
	if text != "" {
		blocks = append(blocks, llm.NewTextBlock(text))
	}
	return buildUserInputBlocks(append(blocks, images...), resolveImage)
}

// buildUserInputBlocks mirrors the dsh openai-responses user-content
// encoding (dsh llm-pi-ai provider.ts:toPiContext): text blocks become
// `{type:"input_text", text:…}`; image blocks fetch bytes through
// resolveImage and emit `{type:"input_image", image_url:"data:…;base64,…"}`.
// Returns an error when an image block is present but resolveImage is
// nil (the route does not support vision).
func buildUserInputBlocks(blocks []llm.ContentBlock, resolveImage func(string) ([]byte, string, error)) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case llm.BlockText:
			out = append(out, map[string]any{"type": "input_text", "text": b.Text})
		case llm.BlockImage:
			if resolveImage == nil {
				return nil, fmt.Errorf("openairesponses: image content present but ResolveImage is nil")
			}
			data, mime, err := resolveImage(b.AttachmentID)
			if err != nil {
				return nil, fmt.Errorf("openairesponses: resolve image %s: %w", b.AttachmentID, err)
			}
			if mime == "" {
				mime = b.MediaType
			}
			out = append(out, map[string]any{
				"type":      "input_image",
				"image_url": fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(data)),
			})
		}
	}
	return out, nil
}

// callIDFromToolCallID extracts the user-stable call_id from a harness
// tool-call id. dsh stores Responses tool calls as `${call_id}|${item.id}`
// (see openai-responses-shared.js:367); the agent loop persists the full
// string, so when we replay we split on the last "|".
func callIDFromToolCallID(id string) string {
	if i := strings.LastIndex(id, "|"); i >= 0 {
		return id[:i]
	}
	return id
}

// mapTools converts harness tool schemas to the Responses `tools` array.
// dsh openai-responses-shared.js:271 — type=function with name/description/
// parameters. Strict mode is omitted (go-harness has no model.compat yet).
func mapTools(tools []llm.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		params, err := losslessjson.Marshal(t.Parameters)
		if err != nil {
			params = []byte("{}")
		}
		out = append(out, map[string]any{
			"type":        "function",
			"name":        llm.WireToolName(t.Name),
			"description": t.Description,
			"parameters":  json.RawMessage(params),
		})
	}
	return out
}

// --- SSE stream parsing --------------------------------------------------

// slot tracks one in-flight output item by its server-assigned output_index.
// chunkIndex is the harness-side block index used in StreamChunk; the
// runtime correlates blocks by this index.
type slot struct {
	itemType   string // reasoning | message | function_call
	block      llm.ContentBlock
	chunkIndex int
	textBuf    strings.Builder
	argsBuf    strings.Builder
}

func parseStream(prefix string, body io.Reader, yield func(llm.StreamChunk) error) error {
	slots := map[int]*slot{}
	chunkSeq := 0
	sawToolCall := false
	finished := false

	finish := func(reason string) error {
		// Close any unterminated slots defensively. In practice
		// response.completed always follows output_item.done for each item.
		for _, s := range slots {
			if err := yield(llm.StreamChunk{
				Type:  llm.ChunkBlockEnd,
				Index: s.chunkIndex,
				Block: cloneBlock(&s.block),
			}); err != nil {
				return err
			}
		}
		return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: reason})
	}

	return sse.Parse(body, func(ev sse.Event) error {
		if err := llm.StreamFailure(prefix, ev.Event, ev.Data); err != nil {
			return err
		}
		if finished {
			return nil
		}
		if ev.Data == "[DONE]" {
			finished = true
			reason := llm.FinishStop
			if sawToolCall {
				reason = llm.FinishToolCalls
			}
			return finish(reason)
		}
		// Each event's payload is JSON. OpenAI Responses always sets
		// `event:` so we dispatch on that rather than sniffing the body.
		var evt struct {
			Type        string `json:"type"`
			OutputIndex int    `json:"output_index"`
			Item        *struct {
				Type    string `json:"type"`
				ID      string `json:"id"`
				CallID  string `json:"call_id"`
				Name    string `json:"name"`
				Phase   string `json:"phase"`
				Summary []struct {
					Text string `json:"text"`
				} `json:"summary"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Delta string `json:"delta"`
			// response.completed payload (response.usage / response.status)
			Response *struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Usage  *struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					TotalTokens        int `json:"total_tokens"`
					InputTokensDetails *struct {
						CachedTokens  int `json:"cached_tokens"`
						CacheWriteTok int `json:"cache_write_tokens"`
					} `json:"input_tokens_details"`
					OutputTokensDetails *struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"output_tokens_details"`
				} `json:"usage"`
				IncompleteDetails *struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
				Output []struct {
					Type             string `json:"type"`
					ID               string `json:"id"`
					EncryptedContent string `json:"encrypted_content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
			return llm.NewLlmError(llm.CodeProvider, prefix+": bad event")
		}

		switch evt.Type {
		case "response.created":
			// Nothing to emit; the response.id is captured via response.completed.
		case "response.output_item.added":
			s := &slot{itemType: safeDeref(evt.Item).Type, chunkIndex: chunkSeq}
			chunkSeq++
			switch s.itemType {
			case "reasoning":
				s.block = llm.ContentBlock{Type: llm.BlockReasoning}
				slots[evt.OutputIndex] = s
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: s.chunkIndex, BlockType: llm.BlockReasoning,
				}); err != nil {
					return err
				}
			case "message":
				s.block = llm.ContentBlock{Type: llm.BlockText}
				slots[evt.OutputIndex] = s
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: s.chunkIndex, BlockType: llm.BlockText,
				}); err != nil {
					return err
				}
			case "function_call":
				it := safeDeref(evt.Item)
				s.block = llm.ContentBlock{
					Type: llm.BlockToolCall,
					// dsh stores `${call_id}|${item.id}` so the agent loop
					// can replay the item id back as the wire `id` field
					// (openai-responses-shared.js:367).
					CallID:    joinCallAndItemID(it.CallID, it.ID),
					CallName:  it.Name,
					Arguments: it.Arguments,
					ItemID:    it.ID,
				}
				sawToolCall = true
				slots[evt.OutputIndex] = s
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: s.chunkIndex, BlockType: llm.BlockToolCall,
				}); err != nil {
					return err
				}
			}
		case "response.output_text.delta", "response.refusal.delta":
			s, ok := slots[evt.OutputIndex]
			if !ok {
				return nil
			}
			s.textBuf.WriteString(evt.Delta)
			if err := yield(llm.StreamChunk{
				Type: llm.ChunkTextDelta, Index: s.chunkIndex, Text: evt.Delta,
			}); err != nil {
				return err
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			s, ok := slots[evt.OutputIndex]
			if !ok {
				return nil
			}
			s.textBuf.WriteString(evt.Delta)
			if err := yield(llm.StreamChunk{
				Type: llm.ChunkReasoningDelta, Index: s.chunkIndex, Text: evt.Delta,
			}); err != nil {
				return err
			}
		case "response.reasoning_summary_part.done":
			s, ok := slots[evt.OutputIndex]
			if !ok {
				return nil
			}
			// Two newlines separate reasoning summary parts (dsh
			// openai-responses-shared.js:493). Render as a separator so
			// the rendered text preserves the boundary.
			s.textBuf.WriteString("\n\n")
			if err := yield(llm.StreamChunk{
				Type: llm.ChunkReasoningDelta, Index: s.chunkIndex, Text: "\n\n",
			}); err != nil {
				return err
			}
		case "response.function_call_arguments.delta":
			s, ok := slots[evt.OutputIndex]
			if !ok {
				return nil
			}
			s.argsBuf.WriteString(evt.Delta)
			if err := yield(llm.StreamChunk{
				Type: llm.ChunkToolCallDelta, Index: s.chunkIndex,
				CallID: s.block.CallID, CallName: s.block.CallName,
				ArgumentsDelta: evt.Delta,
			}); err != nil {
				return err
			}
		case "response.output_item.done":
			s, ok := slots[evt.OutputIndex]
			if !ok {
				return nil
			}
			it := safeDeref(evt.Item)
			switch s.itemType {
			case "reasoning":
				// Compose the final text from the summary or content arrays,
				// matching dsh openai-responses-shared.js:578.
				summary := ""
				for _, p := range it.Summary {
					if summary != "" {
						summary += "\n\n"
					}
					summary += p.Text
				}
				content := ""
				for _, c := range it.Content {
					if content != "" {
						content += "\n\n"
					}
					content += c.Text
				}
				final := summary
				if final == "" {
					final = content
				}
				if final == "" {
					final = s.textBuf.String()
				}
				s.block.Text = final
				// Persist the full reasoning item as JSON in Signature so
				// the next turn can replay it byte-for-byte. dsh
				// openai-responses-shared.js:582.
				sig := reasoningItemJSON(it)
				if sig != "" {
					s.block.Signature = sig
				}
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockEnd, Index: s.chunkIndex, Block: cloneBlock(&s.block),
				}); err != nil {
					return err
				}
			case "message":
				final := ""
				for _, c := range it.Content {
					if c.Type == "output_text" || c.Type == "refusal" {
						final += c.Text
					}
				}
				if final == "" {
					final = s.textBuf.String()
				}
				s.block.Text = final
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockEnd, Index: s.chunkIndex, Block: cloneBlock(&s.block),
				}); err != nil {
					return err
				}
			case "function_call":
				if it.Arguments != "" {
					s.block.Arguments = it.Arguments
				} else {
					s.block.Arguments = s.argsBuf.String()
				}
				if it.ID != "" {
					s.block.ItemID = it.ID
				}
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockEnd, Index: s.chunkIndex, Block: cloneBlock(&s.block),
				}); err != nil {
					return err
				}
			}
			delete(slots, evt.OutputIndex)
		case "response.completed":
			finished = true
			resp := safeDeref(evt.Response)
			reason := mapStopReason(resp.Status, reasonOf(resp.IncompleteDetails))
			if reason == llm.FinishStop && sawToolCall {
				reason = llm.FinishToolCalls
			}
			if resp.Usage != nil {
				cached := 0
				cacheWrite := 0
				if d := resp.Usage.InputTokensDetails; d != nil {
					cached = d.CachedTokens
					cacheWrite = d.CacheWriteTok
				}
				reasoningTokens := 0
				if d := resp.Usage.OutputTokensDetails; d != nil {
					reasoningTokens = d.ReasoningTokens
				}
				input := resp.Usage.InputTokens - cached - cacheWrite
				if input < 0 {
					input = 0
				}
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkUsage,
					Usage: &llm.TokenUsage{
						InputTokens:      input,
						OutputTokens:     resp.Usage.OutputTokens,
						CacheReadTokens:  cached,
						CacheWriteTokens: cacheWrite,
						ReasoningTokens:  reasoningTokens,
					},
				}); err != nil {
					return err
				}
			}
			return finish(reason)
		}
		return nil
	})
}

// --- helpers -------------------------------------------------------------

func safeDeref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

func reasonOf(d *struct {
	Reason string `json:"reason"`
}) string {
	if d == nil {
		return ""
	}
	return d.Reason
}

// joinCallAndItemID combines call_id and item.id the way dsh stores tool
// call ids on the harness side (openai-responses-shared.js:367).
func joinCallAndItemID(callID, itemID string) string {
	if itemID == "" {
		return callID
	}
	return callID + "|" + itemID
}

// reasoningItemJSON persists the full reasoning item so the next turn can
// replay it byte-for-byte (dsh openai-responses-shared.js:582 stores
// JSON.stringify(item) in block.thinkingSignature). We re-marshal from a
// narrow struct to drop the noise and keep the persisted size small.
func reasoningItemJSON(it struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	CallID  string `json:"call_id"`
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Arguments string `json:"arguments"`
}) string {
	if it.Type == "" {
		return ""
	}
	out := map[string]any{"type": it.Type}
	if it.ID != "" {
		out["id"] = it.ID
	}
	if len(it.Summary) > 0 {
		var sum []map[string]any
		for _, s := range it.Summary {
			sum = append(sum, map[string]any{"type": "summary_text", "text": s.Text})
		}
		out["summary"] = sum
	}
	if len(it.Content) > 0 {
		var cnt []map[string]any
		for _, c := range it.Content {
			cnt = append(cnt, map[string]any{"type": c.Type, "text": c.Text})
		}
		out["content"] = cnt
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(raw)
}

func cloneBlock(b *llm.ContentBlock) *llm.ContentBlock {
	cp := *b
	return &cp
}

// mapStopReason mirrors dsh openai-responses-shared.js:467 — the response
// status and optional incomplete_details.reason map to harness finish
// reasons.
func mapStopReason(status, incompleteReason string) string {
	if status != "incomplete" {
		return llm.FinishStop
	}
	switch incompleteReason {
	case "max_output_tokens":
		return llm.FinishMaxTokens
	case "content_filter":
		return llm.FinishError
	default:
		return llm.FinishError
	}
}
