// Package anthropicmessages streams Anthropic's /v1/messages wire protocol
// into the harness StreamChunk vocabulary (Go port of @earendil-works/pi-ai
// api/anthropic-messages.js).
//
// Wire shape:
//   - POST {baseURL}/v1/messages
//   - Auth: x-api-key: <key> + anthropic-version: 2023-06-01
//   - Body: { model, messages, system, max_tokens, tools, thinking, stream }
//   - SSE frames carry an `event:` line. The events that drive chunk
//     dispatch are message_start / content_block_start /
//     content_block_delta / content_block_stop / message_delta /
//     message_stop.
//
// Stop reason mapping (message_delta.stop_reason):
//
//	end_turn | pause_turn | stop_sequence   -> stop
//	max_tokens                              -> max-tokens
//	tool_use                                -> tool-calls
//	refusal | sensitive                     -> error
//	unknown                                 -> error
//
// Usage: built by llm-pi-ai's adapter switch when routeConfig.api is
// "anthropic-messages".
package anthropicmessages

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
	"go-harness/util/sse"
)

// AnthropicVersion is the API version header value (dsh anthropic-messages.js:31).
const AnthropicVersion = "2023-06-01"

// Request is one streamed Anthropic Messages call.
type Request struct {
	// BaseURL is the route endpoint; "/v1/messages" is appended.
	BaseURL string
	// APIKey is the resolved API key (sent as x-api-key).
	APIKey string
	// Headers are extra request headers; x-api-key, anthropic-version,
	// content-type are always set here and win.
	Headers map[string]string
	// Options is the assembled model request.
	Options llm.GenerateOptions
	// DefaultMaxTokens caps output when Options.MaxTokens is unset (<= 0).
	// Anthropic REQUIRES max_tokens — when the resolved value is still
	// non-positive we send DefaultMaxTokens or fail with an LlmError.
	DefaultMaxTokens int
	// DefaultReasoningEffort is applied when Options.ReasoningEffort is empty.
	// "off" disables thinking entirely.
	DefaultReasoningEffort string
	// ThinkingBudget is the budget_tokens passed to thinking.enabled when
	// reasoning is on. Default 1024 (dsh anthropic-messages.js:794).
	ThinkingBudget int
	// ForceAdaptiveThinking, when true, emits thinking:{type:"adaptive"} so
	// Anthropic picks the budget server-side. False (default) emits
	// thinking:{type:"enabled", budget_tokens}. Mirrors dsh compat
	// .forceAdaptiveThinking.
	ForceAdaptiveThinking bool
	// SupportsTemperature, when false, omits the temperature request field
	// (Anthropic extended thinking disallows top-p/top-k/temperature).
	// Default true to keep parity. Mirrors dsh compat.supportsTemperature.
	SupportsTemperature bool
	// AllowEmptySignature, when true, replays an empty signature verbatim
	// instead of dropping the thinking block. Default false preserves
	// drop-on-empty, which is the conservative call for the legacy default.
	AllowEmptySignature bool
	// ErrPrefix labels errors (e.g. "llm-pi-ai: anthropic").
	ErrPrefix string
}

// EffortOff is the harness-internal reasoning-effort sentinel meaning
// "do not reason". Never sent on the wire.
const EffortOff = "off"

const defaultThinkingBudget = 1024

// Stream runs one streamed Anthropic Messages call and yields StreamChunks.
// Every successful stream ends with a terminal finish chunk; a transport
// or provider failure returns an *llm.LlmError the runtime normalizes.
func Stream(ctx context.Context, client *http.Client, r Request, yield func(llm.StreamChunk) error) error {
	prefix := r.ErrPrefix
	if prefix == "" {
		prefix = "anthropic-messages"
	}
	maxTokens := r.Options.MaxTokens
	if maxTokens <= 0 {
		maxTokens = r.DefaultMaxTokens
	}
	if maxTokens <= 0 {
		return llm.NewLlmError(llm.CodeProvider,
			prefix+": anthropic-messages requires max_tokens (set route.defaultMaxTokens or options.maxTokens)")
	}
	body, err := buildRequest(r, maxTokens)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(r.BaseURL, "/")+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return llm.NewLlmError(llm.CodeInvalidRequest, prefix+" API 地址格式错误，请检查协议和主机名")
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", r.APIKey)
	req.Header.Set("anthropic-version", AnthropicVersion)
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

func buildRequest(r Request, maxTokens int) (map[string]any, error) {
	msgs, err := mapMessages(r.Options.Messages, r.Options.ResolveImage, r.AllowEmptySignature)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":      r.Options.Model,
		"messages":   msgs,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if r.Options.System != "" {
		// Single text block; Anthropic permits array form for richer
		// multi-block system prompts. dsh always uses array form.
		body["system"] = []map[string]any{{"type": "text", "text": r.Options.System}}
	}
	if tools := mapTools(r.Options.Tools); len(tools) > 0 {
		body["tools"] = tools
	}
	if r.Options.Temperature != nil && r.SupportsTemperature {
		body["temperature"] = *r.Options.Temperature
	}

	effort := r.Options.ReasoningEffort
	if effort == "" {
		effort = r.DefaultReasoningEffort
	}
	switch {
	case effort == EffortOff || effort == "":
		// No thinking block at all. Anthropic models without thinking
		// still get a clean request.
	case effort != "":
		budget := r.ThinkingBudget
		if budget <= 0 {
			budget = defaultThinkingBudget
		}
		thinking := map[string]any{}
		if r.ForceAdaptiveThinking {
			// Anthropic 4.5+ adaptive mode: server picks the budget; the
			// budget_tokens field is omitted entirely.
			thinking["type"] = "adaptive"
		} else {
			thinking["type"] = "enabled"
			thinking["budget_tokens"] = budget
		}
		body["thinking"] = thinking
	}
	return body, nil
}

// mapMessages converts harness messages to Anthropic's wire shape.
// Tool results become user messages carrying a `tool_result` block;
// consecutive tool results are merged into one user message (dsh
// anthropic-messages.js:961).
//
// allowEmptySignature, when true, replays an empty thinking signature
// verbatim instead of dropping the block (dsh compat.allowEmptySignature).
func mapMessages(messages []llm.Message, resolveImage func(string) ([]byte, string, error), allowEmptySignature bool) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(messages))
	for i := 0; i < len(messages); i++ {
		m := messages[i]
		if m.IsToolResult() {
			// Merge consecutive tool-result messages into one user
			// message with multiple tool_result blocks.
			results := make([]map[string]any, 0, 1)
			for ; i < len(messages) && messages[i].IsToolResult(); i++ {
				callID, content, isError := messages[i].ToolResult()
				resultContent, err := toolResultContent(content, resolveImage)
				if err != nil {
					return nil, err
				}
				results = append(results, map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     resultContent,
					"is_error":    isError,
				})
			}
			i--
			out = append(out, map[string]any{"role": "user", "content": results})
			continue
		}
		switch m.Role {
		case llm.RoleUser:
			if len(m.Content) == 0 {
				continue
			}
			parts, err := buildUserContentBlocks(m.Content, resolveImage)
			if err != nil {
				return nil, err
			}
			if len(parts) == 0 {
				continue
			}
			out = append(out, map[string]any{"role": "user", "content": parts})
		case llm.RoleAssistant:
			blocks := make([]map[string]any, 0, len(m.Content))
			for _, b := range m.Content {
				switch b.Type {
				case llm.BlockText:
					if b.Text == "" {
						continue
					}
					blocks = append(blocks, map[string]any{"type": "text", "text": b.Text})
				case llm.BlockReasoning:
					if b.Signature == "" && !allowEmptySignature {
						// No signature: this reasoning block has no
						// replayable state. Drop it so Anthropic doesn't
						// reject the request with a missing signature.
						// compat.allowEmptySignature=true keeps the block
						// verbatim when the deployment requires it.
						continue
					}
					var sig map[string]any
					if err := json.Unmarshal([]byte(b.Signature), &sig); err == nil {
						// Pass through verbatim — the harness stores the
						// redacted_thinking block or the thinking+signature
						// pair dsh assembled.
						blocks = append(blocks, sig)
					}
				case llm.BlockToolCall:
					args := b.Arguments
					if args == "" {
						args = "{}"
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    b.CallID,
						"name":  llm.WireToolName(b.CallName),
						"input": json.RawMessage(args),
					})
				}
			}
			if len(blocks) == 0 {
				continue
			}
			out = append(out, map[string]any{"role": "assistant", "content": blocks})
		}
	}
	return out, nil
}

// buildUserContentBlocks emits the Anthropic user-content array:
// text blocks become `{type:"text", text:…}`; image blocks fetch
// bytes via resolveImage and emit
// `{type:"image", source:{type:"base64", media_type, data}}`.
// Returns an error when an image block is present but resolveImage is
// nil (the route does not support vision).
func buildUserContentBlocks(blocks []llm.ContentBlock, resolveImage func(string) ([]byte, string, error)) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case llm.BlockText:
			out = append(out, map[string]any{"type": "text", "text": b.Text})
		case llm.BlockImage:
			if resolveImage == nil {
				return nil, fmt.Errorf("anthropicmessages: image content present but ResolveImage is nil")
			}
			data, mime, err := resolveImage(b.AttachmentID)
			if err != nil {
				return nil, fmt.Errorf("anthropicmessages: resolve image %s: %w", b.AttachmentID, err)
			}
			if mime == "" {
				mime = b.MediaType
			}
			out = append(out, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": mime,
					"data":       base64.StdEncoding.EncodeToString(data),
				},
			})
		}
	}
	return out, nil
}

// toolResultContent is pi-ai convertContentBlocks: text-only results stay
// a string; with images (and a resolver) the result is a block array,
// led by a placeholder when it has no text.
func toolResultContent(content []llm.ContentBlock, resolveImage func(string) ([]byte, string, error)) (any, error) {
	hasImage := false
	for _, b := range content {
		hasImage = hasImage || b.Type == llm.BlockImage
	}
	if !hasImage || resolveImage == nil {
		return extractText(content), nil
	}
	blocks, err := buildUserContentBlocks(content, resolveImage)
	if err != nil {
		return nil, err
	}
	if extractText(content) == "" {
		blocks = append([]map[string]any{{"type": "text", "text": "(see attached image)"}}, blocks...)
	}
	return blocks, nil
}

// extractText flattens a content block slice to a single string for tool
// result / plain user message rendering.
func extractText(blocks []llm.ContentBlock) string {
	var b strings.Builder
	for _, c := range blocks {
		if c.Type == llm.BlockText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// mapTools converts harness tool schemas to Anthropic's wire shape.
// dsh anthropic-messages.js:1007 — input_schema is the legacy form; the
// strict / additionalProperties etc. knobs are omitted in this port (no
// model.compat yet).
func mapTools(tools []llm.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		params, err := losslessjson.Marshal(t.Parameters)
		if err != nil {
			params = []byte(`{"type":"object","properties":{}}`)
		}
		out = append(out, map[string]any{
			"name":         llm.WireToolName(t.Name),
			"description":  t.Description,
			"input_schema": json.RawMessage(params),
		})
	}
	return out
}

// --- SSE stream parsing --------------------------------------------------

// slot tracks one in-flight content block by its server-assigned index.
type slot struct {
	blockType string // text | thinking | tool_use | redacted_thinking
	textBuf   strings.Builder
	thinking  strings.Builder
	signature strings.Builder
	callID    string
	toolName  string
	argsBuf   strings.Builder
}

func parseStream(prefix string, body io.Reader, yield func(llm.StreamChunk) error) error {
	slots := map[int]*slot{}
	// message_start usage — preserved when message_delta omits it
	// (dsh anthropic-messages.js:548-549).
	usage := struct {
		Input      int
		Output     int
		CacheRead  int
		CacheWrite int
		Reasoning  int
	}{}
	stopReason := ""
	stopErrMsg := ""
	finished := false
	finishEmitted := false
	sawToolUse := false

	emitBlockEnd := func(idx int, s *slot) error {
		var block llm.ContentBlock
		switch s.blockType {
		case "text":
			block = llm.ContentBlock{Type: llm.BlockText, Text: s.textBuf.String()}
		case "thinking":
			text := s.thinking.String()
			sig := s.signature.String()
			if text == "" && sig == "" {
				// Empty thinking — drop rather than emit a vacuous block.
				return nil
			}
			block = llm.ContentBlock{Type: llm.BlockReasoning, Text: text, Signature: sig}
		case "redacted_thinking":
			// dsh anthropic-messages.js:428 — the user-visible text is
			// "[Reasoning redacted]" and the signature carries the
			// encrypted payload needed for replay.
			block = llm.ContentBlock{
				Type:      llm.BlockReasoning,
				Text:      "[Reasoning redacted]",
				Signature: s.signature.String(),
			}
		case "tool_use":
			block = llm.ContentBlock{
				Type:      llm.BlockToolCall,
				CallID:    s.callID,
				CallName:  s.toolName,
				Arguments: s.argsBuf.String(),
			}
		default:
			return nil
		}
		return yield(llm.StreamChunk{
			Type:  llm.ChunkBlockEnd,
			Index: idx,
			Block: &block,
		})
	}

	finish := func() error {
		if finishEmitted {
			return nil
		}
		finishEmitted = true
		// Defensive close of any unterminated slots. In practice
		// content_block_stop arrives for every block before message_delta.
		for idx, s := range slots {
			if err := emitBlockEnd(idx, s); err != nil {
				return err
			}
		}
		// Usage chunk: build from accumulated fields. Anthropic reports
		// input_tokens once in message_start and may omit it from
		// message_delta, so prefer the delta values when present.
		if err := yield(llm.StreamChunk{
			Type: llm.ChunkUsage,
			Usage: &llm.TokenUsage{
				InputTokens:      usage.Input,
				OutputTokens:     usage.Output,
				CacheReadTokens:  usage.CacheRead,
				CacheWriteTokens: usage.CacheWrite,
				ReasoningTokens:  usage.Reasoning,
			},
		}); err != nil {
			return err
		}
		// Map stop_reason.
		reason, errMsg := mapStopReason(stopReason)
		if errMsg != "" {
			stopErrMsg = errMsg
		}
		if sawToolUse && reason == llm.FinishStop {
			reason = llm.FinishToolCalls
		}
		finish := llm.StreamChunk{Type: llm.ChunkFinish, Reason: reason}
		if stopErrMsg != "" {
			finish.Failure = &llm.LlmFailure{
				Code:    llm.CodeProvider,
				Message: stopErrMsg,
			}
		}
		return yield(finish)
	}

	return sse.Parse(body, func(ev sse.Event) error {
		if err := llm.StreamFailure(prefix, ev.Event, ev.Data); err != nil {
			return err
		}
		if finished {
			return nil
		}
		switch ev.Event {
		case "message_start":
			var evt struct {
				Message struct {
					ID    string `json:"id"`
					Usage struct {
						InputTokens              int `json:"input_tokens"`
						OutputTokens             int `json:"output_tokens"`
						CacheReadInputTokens     int `json:"cache_read_input_tokens"`
						CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
				return llm.NewLlmError(llm.CodeProvider, prefix+": bad message_start")
			}
			usage.Input = evt.Message.Usage.InputTokens
			usage.Output = evt.Message.Usage.OutputTokens
			usage.CacheRead = evt.Message.Usage.CacheReadInputTokens
			usage.CacheWrite = evt.Message.Usage.CacheCreationInputTokens
		case "content_block_start":
			var evt struct {
				Index        int    `json:"index"`
				BlockType    string `json:"type"`
				ContentBlock struct {
					Type      string          `json:"type"`
					Text      string          `json:"text"`
					Thinking  string          `json:"thinking"`
					Signature string          `json:"signature"`
					ID        string          `json:"id"`
					Name      string          `json:"name"`
					Input     json.RawMessage `json:"input"`
					Data      string          `json:"data"`
				} `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
				return llm.NewLlmError(llm.CodeProvider, prefix+": bad content_block_start")
			}
			s := &slot{blockType: evt.ContentBlock.Type}
			switch evt.ContentBlock.Type {
			case "text":
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: evt.Index, BlockType: llm.BlockText,
				}); err != nil {
					return err
				}
				if evt.ContentBlock.Text != "" {
					s.textBuf.WriteString(evt.ContentBlock.Text)
					if err := yield(llm.StreamChunk{
						Type: llm.ChunkTextDelta, Index: evt.Index, Text: evt.ContentBlock.Text,
					}); err != nil {
						return err
					}
				}
			case "thinking":
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: evt.Index, BlockType: llm.BlockReasoning,
				}); err != nil {
					return err
				}
				if evt.ContentBlock.Thinking != "" {
					s.thinking.WriteString(evt.ContentBlock.Thinking)
					if err := yield(llm.StreamChunk{
						Type: llm.ChunkReasoningDelta, Index: evt.Index, Text: evt.ContentBlock.Thinking,
					}); err != nil {
						return err
					}
				}
				if evt.ContentBlock.Signature != "" {
					s.signature.WriteString(evt.ContentBlock.Signature)
				}
			case "redacted_thinking":
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: evt.Index, BlockType: llm.BlockReasoning,
				}); err != nil {
					return err
				}
				s.signature.WriteString(evt.ContentBlock.Data)
			case "tool_use":
				sawToolUse = true
				s.callID = evt.ContentBlock.ID
				s.toolName = evt.ContentBlock.Name
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkBlockStart, Index: evt.Index, BlockType: llm.BlockToolCall,
				}); err != nil {
					return err
				}
				// Only seed argsBuf with non-empty input. Anthropic sends
				// `"input":{}` as the initial block which would corrupt the
				// concatenation with the streamed delta.
				if in := bytes.TrimSpace(evt.ContentBlock.Input); len(in) > 0 && string(in) != "{}" {
					s.argsBuf.Write(in)
				}
			}
			slots[evt.Index] = s
		case "content_block_delta":
			var evt struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
					Signature   string `json:"signature"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
				return llm.NewLlmError(llm.CodeProvider, prefix+": bad content_block_delta")
			}
			s, ok := slots[evt.Index]
			if !ok {
				return nil
			}
			switch evt.Delta.Type {
			case "text_delta":
				s.textBuf.WriteString(evt.Delta.Text)
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkTextDelta, Index: evt.Index, Text: evt.Delta.Text,
				}); err != nil {
					return err
				}
			case "thinking_delta":
				s.thinking.WriteString(evt.Delta.Thinking)
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkReasoningDelta, Index: evt.Index, Text: evt.Delta.Thinking,
				}); err != nil {
					return err
				}
			case "input_json_delta":
				s.argsBuf.WriteString(evt.Delta.PartialJSON)
				if err := yield(llm.StreamChunk{
					Type: llm.ChunkToolCallDelta, Index: evt.Index,
					CallID: s.callID, CallName: s.toolName,
					ArgumentsDelta: evt.Delta.PartialJSON,
				}); err != nil {
					return err
				}
			case "signature_delta":
				// Accumulate — block_end will carry the full signature.
				s.signature.WriteString(evt.Delta.Signature)
			}
		case "content_block_stop":
			var evt struct {
				Index int `json:"index"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
				return llm.NewLlmError(llm.CodeProvider, prefix+": bad content_block_stop")
			}
			s, ok := slots[evt.Index]
			if !ok {
				return nil
			}
			if err := emitBlockEnd(evt.Index, s); err != nil {
				return err
			}
			delete(slots, evt.Index)
		case "message_delta":
			var evt struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage struct {
					InputTokens              int `json:"input_tokens"`
					OutputTokens             int `json:"output_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					OutputTokensDetails      *struct {
						ThinkingTokens int `json:"thinking_tokens"`
					} `json:"output_tokens_details"`
				} `json:"usage"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
				return llm.NewLlmError(llm.CodeProvider, prefix+": bad message_delta")
			}
			if evt.Delta.StopReason != "" {
				stopReason = evt.Delta.StopReason
			}
			// Only overwrite usage fields when present (dsh
			// anthropic-messages.js:548-571).
			if evt.Usage.InputTokens != 0 {
				usage.Input = evt.Usage.InputTokens
			}
			if evt.Usage.OutputTokens != 0 {
				usage.Output = evt.Usage.OutputTokens
			}
			if evt.Usage.CacheReadInputTokens != 0 {
				usage.CacheRead = evt.Usage.CacheReadInputTokens
			}
			if evt.Usage.CacheCreationInputTokens != 0 {
				usage.CacheWrite = evt.Usage.CacheCreationInputTokens
			}
			if evt.Usage.OutputTokensDetails != nil && evt.Usage.OutputTokensDetails.ThinkingTokens != 0 {
				usage.Reasoning = evt.Usage.OutputTokensDetails.ThinkingTokens
			}
		case "message_stop":
			finished = true
			return finish()

		}
		return nil
	})
}

// --- helpers -------------------------------------------------------------

// mapStopReason mirrors dsh anthropic-messages.js:1036.
func mapStopReason(reason string) (string, string) {
	switch reason {
	case "end_turn", "pause_turn", "stop_sequence":
		return llm.FinishStop, ""
	case "max_tokens":
		return llm.FinishMaxTokens, ""
	case "tool_use":
		return llm.FinishToolCalls, ""
	case "refusal":
		return llm.FinishError, "The model refused to complete the request"
	case "sensitive":
		return llm.FinishError, "Provider stopped with: sensitive"
	case "":
		// Anthropic guarantees a stop_reason; an empty one means the
		// stream ended without one. dsh anthropic-messages.js:581 throws
		// in this case — we surface it as an error.
		return llm.FinishError, "anthropic stream ended without a stop reason"
	default:
		return llm.FinishError, "Unhandled stop reason"
	}
}

// ErrStreamMissingAPIKey is exported for tests; the piai adapter layer
// resolves credentials before calling Stream and reports a richer error
// there. openai-responses has the same boundary.
var ErrStreamMissingAPIKey = errors.New("anthropic-messages: API key is required")
