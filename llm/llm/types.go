// Package llm provides the provider-neutral model vocabulary and the
// LlmRuntime service (the Go port of @deepseek-ai/dsh-llm).
//
// Names, chunk vocabulary, and finish reasons are byte-for-byte the TS
// originals (packages/llm/llm/src/types.ts); only the transport differs:
// AsyncIterable becomes a yield callback, AbortSignal becomes
// context.Context.
package llm

import (
	"context"
	"encoding/json"
	"strings"

	"go-harness/util/crypto"
	"go-harness/util/losslessjson"
)

// Content block types (the dsh ContentBlockMap keys).
const (
	BlockText      = "text"
	BlockReasoning = "reasoning"
	BlockImage     = "image"
	// BlockFile is a durable verbatim file reference in user content (dsh
	// FileBlock). It never reaches a provider: LlmRuntime.Stream projects
	// it to handle text (FileHandleText) before the adapter runs.
	BlockFile       = "file"
	BlockToolCall   = "tool-call"
	BlockToolResult = "tool-result"
)

// ContentBlock is one model-facing block (a tagged union in TS; a single
// struct with omitempty fields here, lossless-JSON friendly).
type ContentBlock struct {
	Type string `json:"type"`
	// Text blocks (text | reasoning).
	Text string `json:"text,omitempty"`
	// Tool-call blocks.
	CallID    string `json:"id,omitempty"`
	CallName  string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"` // raw JSON string as produced by the model
	// Tool-result blocks.
	ToolCallID string         `json:"toolCallId,omitempty"`
	Content    []ContentBlock `json:"content,omitempty"`
	IsError    bool           `json:"isError,omitempty"`
	// Image block (Type == BlockImage). AttachmentID is the durable
	// content-addressed reference stored in the session log; bytes are
	// resolved at encode-time via GenerateOptions.ResolveImage so the log
	// stays small (image bytes do not multiply across turns).
	//
	// Wire shape: {type:"image", attachmentId, mediaType, width?, height?,
	// bytes?}. Mirrors dsh ContentBlockMap image shape
	// (packages/llm/llm/src/types.ts); the full dsh ImageAttachmentRef
	// (carrying the image's name, original dimensions, etc.) lives on
	// the wire as a sibling object (ImageBlock.Attachment in dsh), not
	// flattened into ContentBlock. The byte payload is fetched through
	// ResolveImage, not stored on the block.
	AttachmentID string `json:"attachmentId,omitempty"`
	MediaType    string `json:"mediaType,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Bytes        int    `json:"bytes,omitempty"`
	// Name is the user-supplied filename carried by the dsh
	// ImageAttachmentRef.name (optional). Surfaced on the wire under
	// the nested attachment subobject (see MarshalJSON).
	Name string `json:"-"`
	// OriginalDimensions rides the nested image attachment subobject.
	OriginalDimensions *ImageDimensions `json:"-"`
	// Offloaded marks an image occurrence a durable image/offload decision
	// selected (dsh ImageBlock.offloaded): every later request sends its
	// placeholder text instead of the image. Serialized beside `attachment`.
	Offloaded bool `json:"-"`
	// Signature carries the provider-specific opaque payload for a reasoning
	// block (Anthropic: thinking.signature; OpenAI Responses: encrypted_content
	// stored as the reasoning item). Multi-turn replay depends on it; without
	// it the server rejects the next request's thinking block. Empty for text
	// and tool-call blocks. omitempty so adapters that don't surface it
	// (openaicompat chat/completions, which folds reasoning into a flat text
	// buffer) don't perturb existing wire shapes.
	Signature string `json:"signature,omitempty"`
	// ItemID is the provider-side secondary id paired with CallID. OpenAI
	// Responses uses ${call_id}|${item.id} where item.id (fc_xxx) lets the
	// server match function_call items across turns; CallID is the user-stable
	// correlation key. Empty for providers that don't pair ids (Anthropic,
	// openai-completions). omitempty for the same wire-shape reason.
	ItemID string `json:"itemId,omitempty"`
}

// imageAttachmentWire is the dsh wire shape for an image attachment
// subobject. Mirrors packages/attachment/attachment/src/types.ts:11
// (attachmentId / mediaType / bytes are required; width / height /
// name / originalDimensions are optional). We emit it from
// ContentBlock.MarshalJSON and parse it back in UnmarshalJSON so the
// dsh browser's ui-attachment MessageImage slot can read the durable
// ref without a separate decode pass.
type imageAttachmentWire struct {
	AttachmentID string `json:"attachmentId"`
	MediaType    string `json:"mediaType"`
	Bytes        int    `json:"bytes"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Name         string `json:"name,omitempty"`
	// OriginalDimensions are the orientation-applied source dimensions,
	// present only when storage downscaled the image.
	OriginalDimensions *ImageDimensions `json:"originalDimensions,omitempty"`
}

// ImageDimensions is a pixel size (dsh ImageAttachmentRef.originalDimensions).
type ImageDimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// fileAttachmentWire is the dsh FileAttachmentRef wire shape
// (packages/attachment/attachment/src/types.ts).
type fileAttachmentWire struct {
	AttachmentID string `json:"attachmentId"`
	Name         string `json:"name"`
	Bytes        int    `json:"bytes"`
}

// wireAlias avoids recursion in MarshalJSON: a struct cannot marshal
// itself through its own type, so we marshal through an alias whose
// method set does not include MarshalJSON.
type wireAlias ContentBlock

// MarshalJSON emits the dsh image block shape:
//
//	{"type":"image","attachment":{"attachmentId","mediaType","bytes",...}}
//
// for Type == BlockImage. Other block types marshal through the default
// flat field set (text, tool-call, tool-result, reasoning), which is
// what the dsh browser expects (packages/llm/llm/src/types.ts:ContentBlockMap).
//
// The previous flat shape {type:"image", attachmentId, mediaType, ...}
// left the browser's ui-attachment MessageImage slot unable to read
// block.attachment.attachmentId, so it fell back to a generic
// "Attached content" rendering. Wrapping the image payload in
// `attachment:` is the dsh wire shape and unblocks the real image
// preview in the conversation view.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	if b.Type == BlockFile {
		return json.Marshal(struct {
			Type       string             `json:"type"`
			Attachment fileAttachmentWire `json:"attachment"`
		}{Type: BlockFile, Attachment: fileAttachmentWire{AttachmentID: b.AttachmentID, Name: b.Name, Bytes: b.Bytes}})
	}
	if b.Type == BlockImage {
		return json.Marshal(struct {
			Type       string              `json:"type"`
			Attachment imageAttachmentWire `json:"attachment"`
			Offloaded  bool                `json:"offloaded,omitempty"`
		}{
			Type:      BlockImage,
			Offloaded: b.Offloaded,
			Attachment: imageAttachmentWire{
				AttachmentID: b.AttachmentID,
				MediaType:    b.MediaType,
				Bytes:        b.Bytes,
				Width:        b.Width,
				Height:       b.Height,
				Name:         b.Name,

				OriginalDimensions: b.OriginalDimensions,
			},
		})
	}
	return json.Marshal(wireAlias(b))
}

// UnmarshalJSON parses both the nested image wire shape and the legacy
// flat shape. The session log reader tolerates both so a one-time
// migration isn't required — older flat-shape events still decode, and
// newer events write the nested shape.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type       string          `json:"type"`
		Attachment json.RawMessage `json:"attachment"`
		Offloaded  bool            `json:"offloaded"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	if probe.Type == BlockFile && len(probe.Attachment) > 0 {
		var att fileAttachmentWire
		if err := json.Unmarshal(probe.Attachment, &att); err != nil {
			return err
		}
		*b = ContentBlock{Type: BlockFile, AttachmentID: att.AttachmentID, Name: att.Name, Bytes: att.Bytes}
		return nil
	}
	if probe.Type == BlockImage && len(probe.Attachment) > 0 {
		var att imageAttachmentWire
		if err := json.Unmarshal(probe.Attachment, &att); err != nil {
			return err
		}
		b.Type = BlockImage
		b.AttachmentID = att.AttachmentID
		b.MediaType = att.MediaType
		b.Bytes = att.Bytes
		b.Width = att.Width
		b.Height = att.Height
		b.Name = att.Name
		b.OriginalDimensions = att.OriginalDimensions
		b.Offloaded = probe.Offloaded
		return nil
	}
	return json.Unmarshal(data, (*wireAlias)(b))
}

// NewTextBlock builds a text block.
func NewTextBlock(text string) ContentBlock {
	return ContentBlock{Type: BlockText, Text: text}
}

// NewReasoningBlock builds a reasoning block.
func NewReasoningBlock(text string) ContentBlock {
	return ContentBlock{Type: BlockReasoning, Text: text}
}

// NewToolResultBlock builds a tool-result block from rendered content.
func NewToolResultBlock(callID string, content []ContentBlock, isError bool) ContentBlock {
	return ContentBlock{Type: BlockToolResult, ToolCallID: callID, Content: content, IsError: isError}
}

// NewImageBlock builds an image block carrying a durable attachment
// reference. Encode-time resolvers read the bytes via
// GenerateOptions.ResolveImage (no inline base64 in the durable log).
func NewImageBlock(ref ImageAttachmentRef) ContentBlock {
	return ContentBlock{
		Type:         BlockImage,
		AttachmentID: ref.AttachmentID,
		MediaType:    ref.MediaType,
		Width:        ref.Width,
		Height:       ref.Height,
		Bytes:        ref.Bytes,
		Name:         ref.Name,

		OriginalDimensions: ref.OriginalDimensions,
	}
}

// NewFileBlock builds a file block for one durable verbatim upload.
func NewFileBlock(attachmentID, name string, bytes int) ContentBlock {
	return ContentBlock{Type: BlockFile, AttachmentID: attachmentID, Name: name, Bytes: bytes}
}

// ImageAttachmentRef is the durable image reference stored in the
// session event log. This is the provider-neutral shape (the dsh
// `ImageAttachmentRef`, packages/llm/llm/src/types.ts:ImageAttachmentRef);
// core/attachment.ImageAttachmentRef carries the same wire fields but
// is the seam-package form (used by Put/Resolve). They are kept
// structurally identical so the admission layer can pass one where
// the other is expected.
type ImageAttachmentRef struct {
	AttachmentID string `json:"attachmentId"`
	MediaType    string `json:"mediaType"`
	Bytes        int    `json:"bytes"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Name         string `json:"name,omitempty"`

	OriginalDimensions *ImageDimensions `json:"originalDimensions,omitempty"`
}

// Message source kinds (the dsh MessageSourceMap keys).
const (
	SourceUser  = "user"
	SourceTool  = "tool"
	SourceModel = "model"
	// SourcePlugin marks plugin-produced messages (dsh kind='plugin';
	// compaction checkpoints use plugin='compact').
	SourcePlugin = "plugin"
	// SourceSystemPrompt marks the rendered system prompt (dsh 0.1.7
	// SystemMessage.source = {kind: 'system-prompt'}; V3 used
	// {kind: 'plugin', plugin: '@deepseek-ai/dsh-system-prompt'}).
	SourceSystemPrompt = "system-prompt"
	// SourceAgentMessage marks one model-authored message between adjacent
	// Agents — parent to continuable child or back — sent with
	// send_message (dsh kind='agent-message', form='relay').
	SourceAgentMessage = "agent-message"
	// SourceCoordinator and SourceSubagentReport are the pre-0.1.7 kinds
	// that agent-message replaced; kept so older session logs still read.
	SourceCoordinator    = "coordinator"
	SourceSubagentReport = "subagent-report"
	// SourceSubagentSettled marks the runtime's own account of a child
	// settling (dsh kind='subagent-settled', form='notice').
	SourceSubagentSettled = "subagent-settled"
)

// Message source forms (dsh MessageSource.form).
const (
	SourceFormRelay  = "relay"
	SourceFormNotice = "notice"
)

// Message roles (the dsh provider-neutral roles).
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	// RoleTool carries one tool result (dsh 0.1.7 session format V4
	// ToolResultMessage; V3 used a user message wrapping a tool-result block).
	RoleTool = "tool"
)

// Source declares who produced a message (dsh MessageSource).
type Source struct {
	Kind   string `json:"kind"`
	Plugin string `json:"plugin,omitempty"`
	// Compaction checkpoint provenance (kind = plugin, plugin = compact;
	// dsh compactCheckpointSource).
	CompactionID    string `json:"compactionId,omitempty"`
	SourceCommandID string `json:"sourceCommandId,omitempty"`
	// Model provenance (kind = model).
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Tool correlation (kind = tool).
	CallID string `json:"callId,omitempty"`
	// Subagent delivery provenance (kinds coordinator /
	// subagent-report / subagent-settled): the relay/notice context form
	// and the sending session id (dsh CoordinatorMessageSource /
	// SubagentReportMessageSource / SubagentSettledMessageSource).
	Form            string `json:"form,omitempty"`
	SenderSessionID string `json:"senderSessionId,omitempty"`
	// ClientTimeZone is the optional browser-zone provenance of a human
	// subagent prompt (dsh source.clientTimeZone).
	ClientTimeZone string `json:"clientTimeZone,omitempty"`
	// RpcID is the SessionRequestId from the browser's session.prompt
	// RPC (dsh MessageSourceMap['user-rpc']). Front-end echo retirement
	// matches this against pendingSubmissions[].requestId to drop the
	// local echo once the durable event lands; without it every browser
	// prompt renders twice (echo + durable fold node).
	RpcID string `json:"rpcId,omitempty"`
	// Summary is the one-line account of a settled child (kind =
	// subagent-settled).
	Summary string `json:"summary,omitempty"`
	// Version and References are the cross-session snapshot provenance
	// (kind = session-reference, form = recall; dsh SessionReferenceSource).
	// The browser labels the recall node from references[].label.
	Version    int `json:"version,omitempty"`
	References any `json:"references,omitempty"`
	// Metadata is an extensible bag of type-specific provenance fields.
	// dsh's MessageSourceMap is merge-extensible across packages; Go's
	// Source is a closed struct, so plugins attach their discriminant
	// data here as a generic map. The goal-round-driver writes
	// {goalId, revision, round} for source-kind "goal"; other plugins
	// may add their own keys without expanding this struct.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Message is one immutable conversation message (dsh Message).
type Message struct {
	ID      string         `json:"id"`
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
	Source  Source         `json:"source"`
	// ToolCallID / IsError are set on RoleTool messages only (dsh V4
	// ToolResultMessage.toolCallId / isError).
	ToolCallID string `json:"toolCallId,omitempty"`
	IsError    bool   `json:"isError,omitempty"`
}

// IsToolResult reports whether m carries one tool result, in the V4 shape
// (role "tool") or the legacy V3 shape (a user message whose single block
// is a tool-result block).
func (m Message) IsToolResult() bool {
	if m.Role == RoleTool {
		return true
	}
	return m.Role == RoleUser && len(m.Content) == 1 && m.Content[0].Type == BlockToolResult
}

// ToolResult returns the call id, rendered content and error flag of a
// tool-result message in either shape (see IsToolResult).
func (m Message) ToolResult() (callID string, content []ContentBlock, isError bool) {
	if m.Role == RoleTool {
		callID = m.ToolCallID
		if callID == "" {
			callID = m.Source.CallID
		}
		return callID, m.Content, m.IsError
	}
	if len(m.Content) == 1 && m.Content[0].Type == BlockToolResult {
		b := m.Content[0]
		callID = b.ToolCallID
		if callID == "" {
			callID = m.Source.CallID
		}
		return callID, b.Content, b.IsError
	}
	return "", nil, false
}

// UpgradeLegacyToolResult lifts a V3 tool-result message (user role, one
// tool-result block) to the V4 ToolResultMessage shape, keeping its id and
// source (dsh session-format-v3-to-v4 "tool-result representation").
// Any other message is returned unchanged.
func UpgradeLegacyToolResult(m Message) Message {
	if m.Role != RoleUser || !m.IsToolResult() {
		return m
	}
	callID, content, isError := m.ToolResult()
	m.Role = RoleTool
	m.Content = content
	m.ToolCallID = callID
	m.IsError = isError
	if m.Source.CallID == "" {
		m.Source.CallID = callID
	}
	return m
}

// MarshalJSON guarantees the wire contract the client folds on: content is
// ALWAYS an array (dsh ContentBlock[] — a nil slice would serialize as
// null, and the official UI maps over assistant content: null.map throws,
// breaking the whole history page with "Cannot read properties of null").
func (m Message) MarshalJSON() ([]byte, error) {
	type wire Message
	w := wire(m)
	if w.Content == nil {
		w.Content = []ContentBlock{}
	}
	return json.Marshal(w)
}

// mintMessageID is the single mint point for durable message ids (the Go
// port of dsh createMessage, packages/llm/llm/src/message.ts:180-187).
//
// It is deliberately UNEXPORTED, and no constructor below accepts an id.
// Upstream enforces the same thing in the type system — `createMessage`
// takes `input: T & { readonly id?: never }`, so a caller cannot supply an
// id at all. The Go port originally translated the constructors as
// `NewUserMessage(id, text string)`, which handed the "who mints the id"
// decision to every call site; seven call sites then invented seven
// schemes, three of them process-global counters that reset on restart.
// The result was duplicate ids inside one session log, and since the
// browser keys each conversation node by message id, a restored transcript
// silently truncated from the first collision onward.
//
// Message.ID stays exported because persistence has to unmarshal it back
// (core/session/session.go Surface fold), so Go cannot forbid
// `Message{ID: "x"}` outright the way TypeScript can. core/session's append
// path carries the runtime backstop for that residual hole.
func mintMessageID() string { return crypto.RandomUUID() }

// MintMessageID exposes the mint for the durable-log backstop in
// core/session, which has to replace an id that already exists in the log.
//
// This is NOT a way to construct a message: it hands out a fresh unique id
// and gives the caller no say in what that id is, which is exactly the
// property the constructors enforce. Build messages with NewMessage and the
// helpers below — never by filling in Message.ID yourself.
func MintMessageID() string { return mintMessageID() }

// NewMessage builds one identified message. This is the general
// constructor (dsh createMessage); the helpers below are sugar over it.
// The id is minted here and cannot be supplied by the caller.
func NewMessage(role string, content []ContentBlock, source Source) Message {
	return Message{
		ID:      mintMessageID(),
		Role:    role,
		Content: content,
		Source:  source,
	}
}

// NewUserMessage builds a user message with one text block.
func NewUserMessage(text string) Message {
	return NewMessage(RoleUser, []ContentBlock{NewTextBlock(text)}, Source{Kind: SourceUser})
}

// NewAssistantMessage builds an assistant message from assembled blocks.
func NewAssistantMessage(content []ContentBlock, source Source) Message {
	return NewMessage(RoleAssistant, content, source)
}

// NewToolResultMessage builds the V4 tool-role message carrying one tool
// result (dsh 0.1.7 createToolResultMessage):
// {role: "tool", toolCallId, content, isError?, source: {kind: "tool", callId}}.
func NewToolResultMessage(callID string, content []ContentBlock, isError bool) Message {
	m := NewMessage(RoleTool, content, Source{Kind: SourceTool, CallID: callID})
	m.ToolCallID = callID
	m.IsError = isError
	return m
}

// NewSystemMessage builds a system message from one text block (dsh
// createSystemMessage, packages/llm/llm/src/message.ts:163). The id is
// minted by NewMessage — callers cannot supply one, matching the rest of
// the New*Message family.
//
// Source is the canonical dsh plugin source for system messages
// (web-frontend/packages/session/session-format-v2-to-v3/src/payload.ts:
// 236-239 requires `source.kind === 'plugin'` and a non-empty
// `source.plugin` for the V3 canonical form).
func NewSystemMessage(text string) Message {
	return NewMessage(
		RoleSystem,
		[]ContentBlock{NewTextBlock(text)},
		Source{Kind: SourceSystemPrompt},
	)
}

// ToolSchema is the JSON-schema description of a tool sent to the model
// (dsh ToolSchema).
type ToolSchema struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Parameters  losslessjson.Value `json:"parameters"`
}

// WireToolName maps an internal tool name to the provider wire form: only
// [a-zA-Z0-9_-] survives, everything else becomes '_' (DeepSeek's official
// endpoint rejects dotted names; this is the transport-independent tool
// presentation rule). The agent loop keeps the reverse map wire→internal.
func WireToolName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Stream chunk types (the dsh StreamChunk union tags).
const (
	ChunkBlockStart     = "block-start"
	ChunkTextDelta      = "text-delta"
	ChunkReasoningDelta = "reasoning-delta"
	ChunkToolCallDelta  = "tool-call-delta"
	ChunkBlockEnd       = "block-end"
	ChunkUsage          = "usage"
	ChunkFinish         = "finish"
)

// Finish reasons (the dsh FinishReasonMap keys).
const (
	FinishStop      = "stop"
	FinishToolCalls = "tool-calls"
	FinishMaxTokens = "max-tokens"
	FinishAborted   = "aborted"
	FinishError     = "error"
)

// StreamChunk is the raw streaming protocol emitted by adapters (dsh
// StreamChunk). Block indexes correlate interleaved deltas; block-end carries
// the assembled block; usage precedes the terminal finish.
type StreamChunk struct {
	Type string `json:"type"`
	// block-start / deltas / block-end
	// index 是 wire 必填字段（dsh StreamChunk 联合的每个分支都要求
	// index: number）——text 块的 index=0 若被 omitempty 省略，客户端
	// updateChunk 的 blocks[chunk.index] 会落到 blocks[undefined]，
	// 文本块永不渲染（reasoning 块 index=1 不受影响，造成"思考正常、
	// 正文不流式"的假象）。
	Index     int    `json:"index"`
	BlockType string `json:"blockType,omitempty"`
	Text      string `json:"text,omitempty"`
	// tool-call-delta
	CallID         string `json:"id,omitempty"`
	CallName       string `json:"name,omitempty"`
	ArgumentsDelta string `json:"argumentsDelta,omitempty"`
	// block-end
	Block *ContentBlock `json:"block,omitempty"`
	// usage
	Usage *TokenUsage `json:"usage,omitempty"`
	// finish
	Reason  string      `json:"reason,omitempty"`
	Failure *LlmFailure `json:"failure,omitempty"`
}

// TokenUsage is disjoint token accounting (dsh TokenUsage): inputTokens
// excludes cache reads/writes.
type TokenUsage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
	ReasoningTokens  int `json:"reasoningTokens,omitempty"`
}

// LlmFailure is a serializable provider/transport failure (dsh LlmFailure).
type LlmFailure struct {
	Message              string `json:"message"`
	Code                 string `json:"code"`
	Status               int    `json:"status,omitempty"`
	ProviderRetryAfterMs int64  `json:"providerRetryAfterMs,omitempty"`
	RequestID            string `json:"requestId,omitempty"`
	// OffloadImages is how many more of the oldest retained input-image
	// occurrences a route needs offloaded before the request fits its image
	// budget (dsh LlmFailure.offloadImages, set with IMAGE_OFFLOAD_REQUIRED).
	OffloadImages int `json:"offloadImages,omitempty"`
}

// GenerateOptions is one fully assembled model request (dsh GenerateOptions).
type GenerateOptions struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// ReasoningEffort is the adapter-owned effort id (llm-deepseek: off|high|max).
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	// Messages exactly as the provider sees them (after the system slot).
	Messages []Message `json:"messages"`
	// System prompt text (adapters map to the provider's system slot).
	System      string       `json:"system,omitempty"`
	Tools       []ToolSchema `json:"tools,omitempty"`
	Temperature *float64     `json:"temperature,omitempty"`
	MaxTokens   int          `json:"maxTokens,omitempty"`
	Stop        []string     `json:"stop,omitempty"`
	// Signal is the caller-owned cancellation (dsh signal: AbortSignal).
	// Nil falls back to the fiber's std context at dispatch time.
	Signal context.Context
	// SessionID stamps the session for request routing (dsh sessionId).
	SessionID string `json:"sessionId,omitempty"`
	// ResolveImage is the adapter's escape hatch to fetch image bytes
	// for an Image content block. The function takes the durable
	// attachment id (ContentBlock.AttachmentID) and returns the raw
	// bytes + the canonical mime type for the encoder to splice into
	// the provider-specific multipart shape (image_url data: URI /
	// input_image / source.base64). nil means the caller does not
	// support image inputs; adapters refuse the request rather than
	// silently drop image blocks (silently dropping was the pre-Phase-1
	// behavior in all three encoders, see
	// docs/migration.md §11.7).
	ResolveImage func(attachmentID string) (data []byte, mime string, err error)
	// ResolveFilePath returns the read-only execution-world path of a
	// stored file block, or false when it cannot be resolved. Used by
	// the unconditional file → handle-text projection in Stream.
	ResolveFilePath func(attachmentID, name string, bytes int) (string, bool) `json:"-"`
}
