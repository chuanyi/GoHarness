// Package openaicompat is the shared OpenAI-compatible chat/completions SSE
// streaming core used by every OpenAI-shaped route (dsh-llm-deepseek and the
// pi-ai multi-provider adapter). It maps the harness message/stream vocabulary
// to the /chat/completions wire, POSTs a streamed request, and translates the
// SSE frames back into StreamChunks.
//
// Scope: OpenAI chat/completions only (covers OpenAI, DeepSeek, Groq,
// OpenRouter, Together, xAI, Mistral, most gateways, and local vLLM /
// llama.cpp). Anthropic-native and Gemini-native protocols are a follow-up.
package openaicompat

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

// Request is one streamed chat/completions call.
type Request struct {
	// BaseURL is the route endpoint; "/chat/completions" is appended.
	BaseURL string
	// APIKey is the resolved bearer token; empty is a caller error (resolve
	// the credential first and fail with MISSING_CREDENTIAL).
	APIKey string
	// Headers are extra request headers (attribution etc.); Authorization and
	// Content-Type are always set here and win.
	Headers map[string]string
	// Options is the assembled model request.
	Options llm.GenerateOptions
	// DefaultMaxTokens caps output when Options.MaxTokens is unset (<= 0).
	DefaultMaxTokens int
	// DefaultReasoningEffort is applied when Options.ReasoningEffort is empty.
	// Either value being EffortOff omits reasoning_effort entirely.
	DefaultReasoningEffort string
	// ThinkingFormat selects the wire spelling of the reasoning parameter for
	// openai-compatible endpoints whose native form differs from OpenAI's
	// `reasoning_effort`. Empty = OpenAI default (emit `reasoning_effort`).
	// "deepseek" omits the field entirely (DeepSeek's chat/completions has no
	// reasoning_effort; the model is configured for thinking server-side via a
	// separate request knob). Other variants ("openrouter" / "together" /
	// "baseten" / "zai" / "qwen" / "chat-template" / "qwen-chat-template" /
	// "string-thinking" / "ant-ling") follow dsh pi-ai catalog's
	// thinkingFormat vocabulary; current stage only honors the deepseek /
	// default distinction — see go-harness docs/llm-pi-modes.md.
	ThinkingFormat string
	// MaxTokensField selects the request field carrying the output cap.
	// Empty / "max_tokens" = OpenAI Chat Completions legacy form;
	// "max_completion_tokens" = OpenAI o-series / 2024+ form.
	MaxTokensField string
	// SkipReasoningContentPassback, when true, drops the
	// `reasoning_content` passback from outgoing assistant messages
	// even when they carry a reasoning block. Default false (dsh
	// parity — DeepSeek thinking-mode multi-turn safety; memory
	// go-harness-deepseek-reasoning-passback-2026-09-16). A route
	// that targets an openai-compatible gateway whose reasoning
	// passback is not enforced (and may be rejected) sets true via
	// compat.requiresReasoningContentOnAssistantMessages=false.
	SkipReasoningContentPassback bool
	// ErrPrefix labels errors (e.g. "llm-deepseek", "llm-pi-ai: openai").
	ErrPrefix string
}

// EffortOff is the harness-internal reasoning-effort sentinel meaning "do not
// reason". It is never sent on the wire: adapters whose endpoint has a real
// off-variant translate it first, and everyone else omits the field.
const EffortOff = "off"

// Stream runs one streamed chat completion and yields StreamChunks. Every
// successful stream ends with a terminal finish chunk; a transport or provider
// failure returns an *llm.LlmError the runtime normalizes.
func Stream(ctx context.Context, client *http.Client, r Request, yield func(llm.StreamChunk) error) error {
	prefix := r.ErrPrefix
	if prefix == "" {
		prefix = "openai-compat"
	}
	tools, err := mapTools(prefix, r.Options.Tools)
	if err != nil {
		return err
	}
	maxTokens := r.Options.MaxTokens
	if maxTokens <= 0 {
		maxTokens = r.DefaultMaxTokens
	}
	msgs, err := mapMessages(r.Options.Messages, r.Options.System, r.Options.ResolveImage, !r.SkipReasoningContentPassback)
	if err != nil {
		return err
	}
	body := chatRequest{
		Model:       r.Options.Model,
		Messages:    msgs,
		Stream:      true,
		Tools:       tools,
		Temperature: r.Options.Temperature,
		Stop:        r.Options.Stop,
	}
	// Max tokens field selection (dsh compat.maxTokensField): o-series /
	// OpenAI 2024+ deployments refuse the legacy `max_tokens` field and
	// require `max_completion_tokens`. An unrecognized value falls back to
	// `max_tokens` and logs nothing — the runtime reports the failure on
	// the resulting 400, which is the safer end of the failure spectrum
	// (silent field omission would also 400, but with a less actionable
	// diagnostic).
	switch r.MaxTokensField {
	case "", "max_tokens":
		body.MaxTokens = maxTokens
	case "max_completion_tokens":
		body.MaxCompletionTokens = maxTokens
	}
	// "off" is the harness-internal sentinel for "do not reason". Most
	// OpenAI-compatible endpoints have no such variant and reject the literal,
	// so it means "omit the field" here. This applies to the per-request
	// effort as well as the configured default — before, only the default arm
	// honored it, so a session that had recorded "off" sent it raw and every
	// request 400'd. An adapter whose endpoint HAS an explicit off-variant
	// (llm-deepseek: "none") maps the sentinel before calling in.
	//
	// ThinkingFormat decides whether reasoning_effort is emitted at all.
	// DeepSeek's chat/completions endpoint has no such field — the model is
	// configured for thinking server-side, and the field's presence triggers
	// a 400. Other formats ("openrouter" / "together" / etc.) flow through
	// pi-ai's adapter in the dsh build; here we keep the openai default and
	// deepseek-omits pair, which covers the go-harness deployment surface.
	effort := r.Options.ReasoningEffort
	if effort == "" {
		effort = r.DefaultReasoningEffort
	}
	if effort != "" && effort != EffortOff && r.ThinkingFormat != "deepseek" {
		body.ReasoningEffort = effort
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(r.BaseURL, "/")+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return llm.NewLlmError(llm.CodeInvalidRequest, prefix+" API 地址格式错误，请检查协议和主机名")
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if r.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.APIKey)
	}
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

	return streamResponse(prefix, resp.Body, yield)
}

// --- wire types ---------------------------------------------------------

type wireTool struct {
	Type     string     `json:"type"`
	Function wireToolFn `json:"function"`
}

type wireToolFn struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type wireMessage struct {
	Role string `json:"role"`
	// Content 是 DeepSeek/OpenAI 必填字段（tool 消息没 content 即等同
	// "no response"，触发 'insufficient tool messages' 400）。一律不省略
	// ——空内容显式写 "content":""，让端点严格校验始终能看到该字段。
	// assistant 只有 tool_calls 无文本时也会写 "content":""，两端都接受。
	Content any `json:"content"`
	// ReasoningContent 携带 thinking-mode 历史。对齐 dsh
	// packages/llm/llm-deepseek/src/serialize.ts:serializeAssistant
	// (serialize.ts:228-233) 的 passback 规则:DeepSeek 端点在
	// reasoning_effort≠none 的多轮请求里,若历史 assistant 消息缺
	// reasoning_content 会直接 400
	// "The `reasoning_content` in the thinking mode must be passed
	// back to the API"。reasoning-only 的 assistant(content:[]) 也必须
	// 把 reasoning_content 写回,否则下一轮同样 400。
	// 反例:reminder me... 在 assistant-message 流式输出未结束前被 enqueue,
	// 下一轮 turn 复盘 history 时 reasoning 块被 mapMessages 静默丢 →
	// DeepSeek 拒,前端报 "本轮运行失败 llm-deepseek: HTTP 400 ..."。
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	Index    int    `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatRequest struct {
	Model               string        `json:"model"`
	Messages            []wireMessage `json:"messages"`
	Stream              bool          `json:"stream"`
	Tools               []wireTool    `json:"tools,omitempty"`
	Temperature         *float64      `json:"temperature,omitempty"`
	MaxTokens           int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	Stop                []string      `json:"stop,omitempty"`
	ReasoningEffort     string        `json:"reasoning_effort,omitempty"`
}

type chatChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string         `json:"role"`
			Content          string         `json:"content"`
			ReasoningContent string         `json:"reasoning_content"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	PromptCacheHit   int `json:"prompt_cache_hit_tokens"`
	PromptCacheMiss  int `json:"prompt_cache_miss_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens"`
}

// mapMessages converts harness messages to the wire format.
//
// emitReasoningContent controls whether the assistant passback of the
// reasoning block lands on the wire. Default true preserves the DeepSeek
// multi-turn safety (memory go-harness-deepseek-reasoning-passback-2026-09-16);
// per-route compat.requiresReasoningContentOnAssistantMessages can flip it
// off for openai-compatible gateways whose reasoning passback is not
// enforced (and where the field's presence may even be rejected).
func mapMessages(messages []llm.Message, system string, resolveImage func(string) ([]byte, string, error), emitReasoningContent bool) ([]wireMessage, error) {
	out := make([]wireMessage, 0, len(messages)+1)
	if system != "" {
		out = append(out, wireMessage{Role: llm.RoleSystem, Content: system})
	}
	for i := 0; i < len(messages); i++ {
		m := messages[i]
		if m.IsToolResult() {
			// A run of tool results: each becomes a text-only tool message
			// (chat/completions tool messages cannot carry images); their
			// images follow in one user message (pi-ai openai-completions).
			var images []llm.ContentBlock
			for ; i < len(messages) && messages[i].IsToolResult(); i++ {
				callID, content, _ := messages[i].ToolResult()
				text, imgs := splitToolResult(content)
				out = append(out, wireMessage{Role: "tool", ToolCallID: callID, Content: text})
				images = append(images, imgs...)
			}
			i--
			if len(images) > 0 && resolveImage != nil {
				parts, err := buildUserContentParts(images, resolveImage)
				if err != nil {
					return nil, err
				}
				parts = append([]map[string]any{{"type": "text", "text": "Attached image(s) from tool result:"}}, parts...)
				out = append(out, wireMessage{Role: llm.RoleUser, Content: parts})
			}
			continue
		}
		wm := wireMessage{Role: m.Role}
		switch m.Role {
		case llm.RoleUser:
			// Multi-block user content: build the chat/completions
			// `content` array shape (text + image_url data: URI).
			// Falls back to the legacy string form when the message
			// is pure text so the wire shape stays byte-compatible
			// with the pre-image codepath.
			parts, err := buildUserContentParts(m.Content, resolveImage)
			if err != nil {
				return nil, err
			}
			if len(parts) == 1 {
				// Pure text → legacy string form; matches the dsh
				// openai-completions encoding exactly.
				if s, ok := parts[0]["text"].(string); ok {
					wm.Content = s
					break
				}
			}
			wm.Content = parts
		case llm.RoleAssistant:
			// DeepSeek passback rule: thinking-mode 多轮请求里历史
			// assistant 必须带 reasoning_content,否则端点返回 400
			// "The reasoning_content in the thinking mode must be passed
			// back to the API"(官方 thinking_mode 指南要求 tool-call
			// 轮严格 passback,纯文本轮服务端仍按历史读)。我们无差别地
			// 还原 session log 里的 reasoning 块,避免任何 round-trip
			// 触发 400。对齐 dsh
			// packages/llm/llm-deepseek/src/serialize.ts:202-236
			// (serializeAssistant)。
			var text strings.Builder
			var reason strings.Builder
			for _, b := range m.Content {
				switch b.Type {
				case llm.BlockText:
					text.WriteString(b.Text)
				case llm.BlockReasoning:
					// 多个 reasoning 块按 content 顺序拼接(单 turn 内
					// 一般只会有一块,但跨 provider 移植时可能切块)。
					if reason.Len() > 0 {
						reason.WriteString("\n")
					}
					reason.WriteString(b.Text)
				case llm.BlockToolCall:
					wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
						ID:   b.CallID,
						Type: "function",
						Function: struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						}{Name: b.CallName, Arguments: b.Arguments},
					})
				}
			}
			wm.Content = text.String()
			// reasoning-only 消息(text="")时 Content 已为 "",
			// 仍需要把 reasoning_content 写回(dsh 注释明确说"null or
			// missing content with reasoning-only → 400")。
			// SkipReasoningContentPassback=false (default): emit
			// reasoning_content whenever the assistant message carries
			// a reasoning block; deepseek thinking-mode multi-turn safety.
			if reason.Len() > 0 && emitReasoningContent {
				wm.ReasoningContent = reason.String()
			}
		}
		out = append(out, wm)
	}
	return out, nil
}

// splitToolResult joins a tool result's text blocks (a placeholder when
// it has none) and returns its image blocks (pi-ai toolResultText).
func splitToolResult(content []llm.ContentBlock) (string, []llm.ContentBlock) {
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
	// An image-only result gets a placeholder; an empty one stays "" (a
	// string, never null: endpoints reject "role":"tool" + null content).
	if text == "" && len(images) > 0 {
		text = "(see attached image)"
	}
	return text, images
}

// buildUserContentParts walks user content blocks and emits the
// openai-completions `content` array. Text blocks become
// {type:"text", text:...}; image blocks fetch their bytes via
// resolveImage and emit {type:"image_url", image_url:{url:"data:…;base64,…"}}.
// Returns an error when an image block is present but resolveImage is
// nil (caller does not support vision) or when the store lookup fails.
func buildUserContentParts(blocks []llm.ContentBlock, resolveImage func(string) ([]byte, string, error)) ([]map[string]any, error) {
	parts := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case llm.BlockText:
			parts = append(parts, map[string]any{"type": "text", "text": b.Text})
		case llm.BlockImage:
			if resolveImage == nil {
				return nil, fmt.Errorf("openaicompat: image content present but ResolveImage is nil (model route does not declare image input modality)")
			}
			data, mime, err := resolveImage(b.AttachmentID)
			if err != nil {
				return nil, fmt.Errorf("openaicompat: resolve image %s: %w", b.AttachmentID, err)
			}
			if mime == "" {
				mime = b.MediaType
			}
			parts = append(parts, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(data)),
				},
			})
		}
	}
	return parts, nil
}

// mapTools converts harness tool schemas to the wire format, sanitizing names
// to the provider pattern ^[a-zA-Z0-9_-]+$ (the loop owns the reverse map).
func mapTools(prefix string, tools []llm.ToolSchema) ([]wireTool, error) {
	out := make([]wireTool, 0, len(tools))
	for _, t := range tools {
		params, err := losslessjson.Marshal(t.Parameters)
		if err != nil {
			return nil, fmt.Errorf("%s: tool %s parameters: %w", prefix, t.Name, err)
		}
		out = append(out, wireTool{
			Type: "function",
			Function: wireToolFn{
				Name:        llm.WireToolName(t.Name),
				Description: t.Description,
				Parameters:  json.RawMessage(params),
			},
		})
	}
	return out, nil
}

type toolAcc struct {
	id   string
	name string
	args strings.Builder
	idx  int // first-seen block index, allocated from chunkSeq
}

// streamResponse consumes the SSE stream and emits chunks. Each text/reasoning
// block receives its block index on first-seen (chunkSeq counter), so the
// arrival order on the wire becomes the order the assembler emits blocks.
// Hardcoding text=0 / reasoning=1 (as the previous version did) silently
// reversed the order whenever reasoning streamed first on the wire — the
// front-end "已思考" fold then revealed the thinking row *after* the
// answer. Mirrors @earendil-works/pi-ai's `getContentIndex(block) =
// blocks.indexOf(block)` (insertion-position based) rather than a fixed map.
func streamResponse(prefix string, body io.Reader, yield func(llm.StreamChunk) error) error {
	var (
		textBuf       strings.Builder
		reasonBuf     strings.Builder
		textStarted   bool
		reasonStarted bool
		textIdx       int // block index assigned on first text delta
		reasonIdx     int // block index assigned on first reasoning delta
		chunkSeq      int // monotonically assigned per first-seen block (text/reasoning/tool-call);
		//                 shared across types so wire Index is unique per block, mirrors pi-ai contentIndex
		tools    = map[int]*toolAcc{}
		toolSeq  []int
		finished bool
	)

	finish := func(reason string) error {
		if textStarted {
			if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: textIdx, Block: &llm.ContentBlock{Type: llm.BlockText, Text: textBuf.String()}}); err != nil {
				return err
			}
		}
		if reasonStarted {
			if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: reasonIdx, Block: &llm.ContentBlock{Type: llm.BlockReasoning, Text: reasonBuf.String()}}); err != nil {
				return err
			}
		}
		for _, i := range toolSeq {
			acc := tools[i]
			if err := yield(llm.StreamChunk{Type: llm.ChunkBlockEnd, Index: acc.idx, Block: &llm.ContentBlock{
				Type: llm.BlockToolCall, CallID: acc.id, CallName: acc.name, Arguments: acc.args.String(),
			}}); err != nil {
				return err
			}
		}
		return yield(llm.StreamChunk{Type: llm.ChunkFinish, Reason: reason})
	}

	reportUsage := func(u *usage) error {
		if u == nil {
			return nil
		}
		input := u.PromptTokens - u.PromptCacheHit - u.PromptCacheMiss
		if input < 0 {
			input = 0
		}
		return yield(llm.StreamChunk{Type: llm.ChunkUsage, Usage: &llm.TokenUsage{
			InputTokens:      input,
			OutputTokens:     u.CompletionTokens,
			CacheReadTokens:  u.PromptCacheHit,
			CacheWriteTokens: u.PromptCacheMiss,
			ReasoningTokens:  u.ReasoningTokens,
		}})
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
			return finish(llm.FinishStop)
		}
		var chunk chatChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			return llm.NewLlmError(llm.CodeProvider, prefix+": bad chunk")
		}
		if len(chunk.Choices) == 0 {
			if chunk.Usage != nil {
				return reportUsage(chunk.Usage)
			}
			return nil
		}
		delta := chunk.Choices[0].Delta
		if delta.Content != "" {
			if !textStarted {
				textStarted = true
				textIdx = chunkSeq
				chunkSeq++
				if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: textIdx, BlockType: llm.BlockText}); err != nil {
					return err
				}
			}
			textBuf.WriteString(delta.Content)
			if err := yield(llm.StreamChunk{Type: llm.ChunkTextDelta, Index: textIdx, Text: delta.Content}); err != nil {
				return err
			}
		}
		if delta.ReasoningContent != "" {
			if !reasonStarted {
				reasonStarted = true
				reasonIdx = chunkSeq
				chunkSeq++
				if err := yield(llm.StreamChunk{Type: llm.ChunkBlockStart, Index: reasonIdx, BlockType: llm.BlockReasoning}); err != nil {
					return err
				}
			}
			reasonBuf.WriteString(delta.ReasoningContent)
			if err := yield(llm.StreamChunk{Type: llm.ChunkReasoningDelta, Index: reasonIdx, Text: delta.ReasoningContent}); err != nil {
				return err
			}
		}
		for _, tc := range delta.ToolCalls {
			acc := tools[tc.Index]
			if acc == nil {
				acc = &toolAcc{idx: chunkSeq}
				chunkSeq++
				tools[tc.Index] = acc
				toolSeq = append(toolSeq, tc.Index)
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function.Name != "" {
				acc.name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				acc.args.WriteString(tc.Function.Arguments)
				if err := yield(llm.StreamChunk{Type: llm.ChunkToolCallDelta, Index: acc.idx, CallID: acc.id, CallName: acc.name, ArgumentsDelta: tc.Function.Arguments}); err != nil {
					return err
				}
			}
		}
		if chunk.Usage != nil {
			if err := reportUsage(chunk.Usage); err != nil {
				return err
			}
		}
		switch chunk.Choices[0].FinishReason {
		case "stop":
			finished = true
			return finish(llm.FinishStop)
		case "tool_calls":
			finished = true
			return finish(llm.FinishToolCalls)
		case "length":
			finished = true
			return finish(llm.FinishMaxTokens)
		}
		return nil
	})
}
