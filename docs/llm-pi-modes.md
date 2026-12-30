# llm-pi-ai wire protocols

`llm/llm-pi-ai` (`go-harness` port of `@deepseek-ai/dsh-llm-pi-ai`) now
serves three wire protocols behind one config-driven adapter:

| `api` value | Wire endpoint | Header auth | Go package |
|---|---|---|---|
| `openai-completions` (default; `openai`, `openai-chat`, `""` all alias) | `POST {baseURL}/chat/completions` | `Authorization: Bearer` | `llm/openaicompat` |
| `openai-responses` | `POST {baseURL}/responses` | `Authorization: Bearer` | `llm/openairesponses` |
| `anthropic-messages` | `POST {baseURL}/v1/messages` | `x-api-key` + `anthropic-version: 2023-06-01` | `llm/anthropicmessages` |

The settings namespace `llm-pi-ai.providers.<name>.api` selects the
protocol; missing `api` defaults to `openai-completions` (the original
behavior).

## Capability matrix

| Capability | openai-completions | openai-responses | anthropic-messages |
|---|---|---|---|
| Chat-style messages | yes | yes (via `input` items) | yes (via `messages`) |
| Tool calling | yes (delta.tool_calls) | yes (`function_call` items) | yes (`tool_use` blocks) |
| Tool result wire | `role: tool` | `function_call_output` | `tool_result` |
| Multi-turn tool id pairing | per-message `tool_call_id` | `${call_id}\|${item.id}` (paired; `item.id` is the server's `fc_xxx`) | server-provided `tool_use.id` |
| Reasoning / thinking | `reasoning_effort` (text delta) | `reasoning: { effort, summary }` + `include: [reasoning.encrypted_content]`; persisted as JSON `Signature` | `thinking: { type: enabled, budget_tokens }`; `signature` persisted as JSON `Signature` |
| Vision (input images) | base64 only (`image_url` data: URI; `requestImageHandleText` text prefix omitted this port v1) | base64 only (`input_image` data: URI) | base64 only (`source: { type: "base64", media_type, data }`) — see `docs/migration.md §11.7` |

> Wire shape: image content blocks are emitted as
> `{type:"image", attachment:{attachmentId, mediaType, bytes, width?, height?, name?}}`
> (dsh nested — packages/llm/llm/src/types.ts:ImageContentBlock). The
> durable `ContentBlock.MarshalJSON` and the wire re-encode in
> `serializeEventForFollow` (commit `4d195fd` + `79d9aca`) both
> round-trip the nested form so the dsh ui-attachment MessageImage
> slot reads `block.attachment.attachmentId` directly.
| Prompt caching | per-provider (`cache_read_input_tokens`) | `prompt_cache_key` from `Options.SessionID`; `prompt_cache_retention: "24h"` when `CacheRetention == "long"` | `cache_control: { type: ephemeral }` on trailing block (this port v1 omits; gap) |
| Temperature | yes | yes | yes (but rejected when thinking is enabled) |
| `max_tokens` semantics | `max_tokens` (optional) | `max_output_tokens` (floored at 16; OpenAI Responses rejects <16) | `max_tokens` (REQUIRED — adapter fails pre-flight with `PROVIDER` if neither route default nor options supply it) |
| Streaming end marker | `data: [DONE]` | `data: [DONE]` | `event: message_stop` |
| Reasoning-effort "off" sentinel | omitted from wire | omitted from wire | omits `thinking` block entirely |
| OAuth login (Claude Pro / ChatGPT) | n/a | n/a | not in this port v1 |

## Configuration shape

A route's profile is a single object under
`providers.<routeName>` in the `llm-pi-ai` settings namespace:

```json
{
  "baseURL": "https://api.example.com/v1",
  "apiKeyEnv": "EXAMPLE_KEY",
  "api": "openai-responses",
  "displayName": "Example Responses",
  "defaultContextWindow": 200000,
  "defaultMaxTokens": 16384,
  "reasoning": "high",
  "models": [
    {"id": "ex-1", "name": "Example 1", "contextWindow": 200000, "maxTokens": 16384,
     "reasoningEfforts": {"off": "", "high": "High"}}
  ]
}
```

`api` must be one of `openai-completions | openai | openai-chat |
openai-responses | anthropic-messages` (the aliases map to
`openai-completions`); the settings schema's protocol union (ref 3)
advertises only `openai-completions | openai-responses |
anthropic-messages` to the frontend's protocol picker.

## ContentBlock extensions for multi-protocol replay

`llm.ContentBlock` carries two new omitempty fields (C1):

- `Signature string \`json:"signature,omitempty"\`` — the
  provider-specific opaque payload for a reasoning block. OpenAI
  Responses: the JSON of the reasoning item (so `encrypted_content`
  survives `store:false` multi-turn replay). Anthropic: the
  `signature` field carried alongside the thinking text. The
  `openaicompat` adapter (chat/completions) doesn't surface it; its
  reasoning handling is a flat text buffer.
- `ItemID string \`json:"itemId,omitempty"\`` — the OpenAI Responses
  secondary id paired with `CallID` (`${call_id}|${item.id}` per dsh
  `openai-responses-shared.js:367`). The agent loop persists both so
  the next request can replay the `id` field and let the server pair
  function_call items across turns. Empty for providers that don't
  pair ids.

Both fields are omitempty so the existing `openai-completions` wire
shape is unchanged for routes that don't use them.

## Event → chunk mapping (per protocol)

### openai-responses

| SSE event | StreamChunk |
|---|---|
| `response.created` | (capture only; no chunk) |
| `response.output_item.added` (reasoning) | `block-start` reasoning |
| `response.output_item.added` (message) | `block-start` text |
| `response.output_item.added` (function_call) | `block-start` tool-call (CallID `${call_id}\|${item.id}`) |
| `response.output_text.delta` / `response.refusal.delta` | `text-delta` |
| `response.reasoning_summary_text.delta` / `response.reasoning_text.delta` | `reasoning-delta` |
| `response.reasoning_summary_part.done` | `reasoning-delta` (separator `\n\n`) |
| `response.function_call_arguments.delta` | `tool-call-delta` |
| `response.output_item.done` (reasoning) | `block-end` reasoning + `Signature = JSON(item)` |
| `response.output_item.done` (message) | `block-end` text |
| `response.output_item.done` (function_call) | `block-end` tool-call (final `Arguments`, `ItemID`) |
| `response.completed` | `usage` (once) + `finish` (status → stop; tool_use seen → tool-calls; `incomplete_details.reason=max_output_tokens` → max-tokens) |
| `data: [DONE]` | (no chunk; `response.completed` is the terminal) |

### anthropic-messages

| SSE event | StreamChunk |
|---|---|
| `message_start` | (capture only; seed initial usage) |
| `content_block_start` (text) | `block-start` text (+ initial text_delta if non-empty) |
| `content_block_start` (thinking) | `block-start` reasoning (+ initial thinking_delta + signature) |
| `content_block_start` (redacted_thinking) | `block-start` reasoning (Signature = `data`) |
| `content_block_start` (tool_use) | `block-start` tool-call (skip `input: {}` to avoid double-prefix) |
| `content_block_delta` (text_delta) | `text-delta` |
| `content_block_delta` (thinking_delta) | `reasoning-delta` |
| `content_block_delta` (input_json_delta) | `tool-call-delta` |
| `content_block_delta` (signature_delta) | (accumulate only; `block-end` carries the joined signature) |
| `content_block_stop` | `block-end` |
| `message_delta` | (accumulate stop_reason + usage overwrites; `output_tokens_details.thinking_tokens` → ReasoningTokens) |
| `message_stop` | `usage` (once) + `finish` |
| `error` | `finish` with `error` reason + `Failure.Message` carrying the error |

Stop reason mapping: `end_turn | pause_turn | stop_sequence` → `stop`,
`max_tokens` → `max-tokens`, `tool_use` → `tool-calls` (overrides `stop`
when any `tool_use` block was seen), `refusal | sensitive | unknown` →
`error` with a `Failure.Message` carrying the explanation.

## Gaps vs dsh upstream

| Gap | Notes |
|---|---|
| Model-level `compat.*` flags | dsh `getAnthropicCompat(model)` / `getCompat(model)` reads `forceAdaptiveThinking`, `supportsToolReferences`, `supportsStrictMode`, etc. This port has no `model.compat` schema field; capabilities are global per-protocol. Adding per-model compat is the next step. |
| OAuth login (`sk-ant-oat`, ChatGPT) | Adapter requires x-api-key / Bearer. OAuth flow is a follow-up. |
| Claude Code identity headers | Skipped (OAuth-only). |
| Adaptive thinking with `output_config.effort` | This port uses budget_tokens only; the API `effort` knob on adaptive-thinking models is a follow-up. |
| Tool reference blocks (Anthropic deferred tools) | Not implemented. |
| Custom-tool calls / OpenAI grammar tools | Not implemented. |
| Azure Responses prompt cache options (`mode: explicit`) | Not implemented (no Azure-specific compat). |
| Prompt caching on Anthropic (`cache_control`) | Cache retention wired via env var; the per-request `cache_control` blocks are a follow-up. |

## Tests

- `llm/openairesponses/openairesponses_test.go` — 7 fixture tests (text,
  tool-call with item id, reasoning with signature, incomplete
  max_output_tokens, request body shape, "off" omission, 401).
- `llm/anthropicmessages/anthropicmessages_test.go` — 8 fixture tests
  (text, tool_use, thinking signature accumulation, request body shape
  with thinking + input_schema, "off" omission, max_tokens required
  pre-flight, 401, refusal → FinishError).
- `llm/llm-pi-ai/piai_test.go` — `TestParseRouteAcceptsThreeProtocols`
  and updated `TestPiaiSettingsSchemaIncludesApiUnion` lock the
  schema and parseRoute wire shape.

### End-to-end tests (live wire, optional)

Two `_e2e_test.go` files (build tag `e2e`) exercise the live wire
against a real Anthropic-compatible and OpenAI-compatible endpoint.
**Skipped unless env vars are set; credentials are never baked into
the source.**

```bash
# Anthropic Messages (e.g. api.minimax.cn/anthropic with claude-sonnet-4-5)
E2E_ANTHROPIC_BASE_URL=https://api.minimax.cn/anthropic \
E2E_ANTHROPIC_API_KEY=sk-cp-... \
E2E_ANTHROPIC_MODEL=claude-sonnet-4-5 \
  go test -tags=e2e -v ./llm/anthropicmessages/...

# OpenAI Responses (e.g. api.minimax.cn/v1 with MiniMax-M3)
E2E_OPENAI_BASE_URL=https://api.minimax.cn/v1 \
E2E_OPENAI_API_KEY=sk-cp-... \
E2E_OPENAI_MODEL=MiniMax-M3 \
  go test -tags=e2e -v ./llm/openairesponses/...
```

Each file covers text completion (verifies auth + finish reason +
usage tokens) and tool calling (verifies item id pairing for
OpenAI Responses, or stop_reason=tool_use for Anthropic).

Verified 2026-09-05 against the api.minimax.cn gateway: anthropic
returns `text="Paris."` and `tool call: id=call_... name=list_dir
args={"path": "/tmp"}`; openai-responses returns `text="Paris."` with
`CacheReadTokens:128` (prompt_cache_key hits) and `tool call:
CallID=call_...|..._fc_0 ItemID=..._fc_0` (the proxy serves a hashed
fc_xxx item id instead of OpenAI's native `fc_<uuid>` — adapter
passes it through verbatim).

