package mcpclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go-harness/core/attachment"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// toolListResult is the wire shape returned by tools/list. The MCP
// spec allows pagination via `nextCursor`; we drain it fully in
// syncTools (dsh listToolsUncached parity).
type toolListResult struct {
	Tools      []mcpTool `json:"tools"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

// mcpTool is one entry in a toolListResult.
type mcpTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Execution    *mcpExecution   `json:"execution,omitempty"`
}

// mcpExecution covers the optional task-based execution extension
// (MCP spec 2025-06-18 § "Execution"). We only honor `taskSupport`
// when it equals "required" (rejected at call time per dsh parity).
type mcpExecution struct {
	TaskSupport string `json:"taskSupport,omitempty"`
}

// toolCallResult is the wire shape returned by tools/call. MCP servers
// may also return a legacy `toolResult` shape; we handle both.
type toolCallResult struct {
	Content           []json.RawMessage `json:"content,omitempty"`
	StructuredContent json.RawMessage   `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError,omitempty"`
	ToolResult        json.RawMessage   `json:"toolResult,omitempty"`
}

// mcpContentBlock is the shape we read from each entry of
// toolCallResult.Content. Intentionally looser than the strict MCP
// schema: this is a network trust boundary.
type mcpContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
	Name     string `json:"name,omitempty"`
	URI      string `json:"uri,omitempty"`
}

// canonicalBase64 rejects URL-safe aliases, embedded whitespace, and
// padding variants. Matches dsh decodeImage CANONICAL_BASE64.
func canonicalBase64(s string) bool {
	if len(s) == 0 || len(s)%4 != 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case c == '+' || c == '/':
		case c == '=' && i >= len(s)-2:
		default:
			return false
		}
	}
	return true
}

// syncTools enumerates the MCP server's tool list, builds go-harness
// ToolDefinitions under public names, and swaps registrations in
// ctx.tools. Two-phase:
//
//  1. Fetch: paginate tools/list and build the next generation of
//     ToolDefinitions in memory. Any failure here keeps the previous
//     generation registered.
//  2. Swap: dispose the previous generation's disposers (if any) and
//     register the new ones. A registration conflict on a public name
//     rolls back the entire attempted generation.
//
// dsh parity (mcp-client/src/tools.ts syncTools).
func syncTools(
	ctx context.Context,
	gen *generation,
	rt *tools.ToolRuntime,
	cfg supervisorConfig,
	log *slog.Logger,
) error {
	// Phase 1: fetch.
	definitions := map[string]*tools.ToolDefinition{}
	seenCursors := map[string]bool{}
	var cursor string
	for {
		resp, err := listTools(ctx, gen, cursor)
		if err != nil {
			return fmt.Errorf("mcp-client(%s): tools/list: %w", cfg.ServerName, err)
		}
		for _, t := range resp.Tools {
			publicName := PublicToolName(cfg.ServerName, t.Name)
			if _, dup := definitions[publicName]; dup {
				return fmt.Errorf(
					"mcp-client(%s): server listed tool %q more than once — invalid tool list",
					cfg.ServerName, t.Name,
				)
			}
			def, err := buildDefinition(gen, cfg, log, publicName, t)
			if err != nil {
				return err
			}
			definitions[publicName] = def
		}
		if resp.NextCursor == "" {
			break
		}
		if seenCursors[resp.NextCursor] {
			return fmt.Errorf(
				"mcp-client(%s): server repeated a tools/list continuation cursor — invalid tool list",
				cfg.ServerName,
			)
		}
		seenCursors[resp.NextCursor] = true
		cursor = resp.NextCursor
	}

	// Phase 2: swap. Snapshot the previous generation's disposers
	// (we dispose AFTER the new generation's registers succeed so a
	// failed registration does not leave the model without tools).
	previous := gen.snapshotDisposers()
	newDisposers := map[string]func(){}
	for publicName, def := range definitions {
		disposer, err := rt.Register(def)
		if err != nil {
			// Roll back any tools we managed to register so the
			// model never sees a partial set.
			for _, d := range newDisposers {
				d()
			}
			log.Error("mcp-client: tool registration failed, no tools registered",
				"err", err, "publicName", publicName, "serverName", cfg.ServerName)
			return err
		}
		newDisposers[publicName] = disposer
	}

	for _, dispose := range previous {
		dispose()
	}
	gen.setTools(newDisposers)
	log.Info("mcp-client: registered tools",
		"count", len(newDisposers), "serverName", cfg.ServerName)
	return nil
}

// listTools issues one tools/list request with optional cursor. Returns
// the parsed result.
func listTools(ctx context.Context, gen *generation, cursor string) (*toolListResult, error) {
	req := jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      gen.sup.nextID.Add(1),
		Method:  "tools/list",
	}
	if cursor != "" {
		req.Params = map[string]any{"cursor": cursor}
	}
	resp, err := gen.request(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("server error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	var out toolListResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return nil, fmt.Errorf("decode tools/list result: %w", err)
	}
	return &out, nil
}

// buildDefinition constructs the go-harness ToolDefinition for one
// MCP tool. The Executor's canonical return value is a McpResult
// shaped object (dsh parity); Render maps it to text.
func buildDefinition(
	gen *generation,
	cfg supervisorConfig,
	log *slog.Logger,
	publicName string,
	t mcpTool,
) (*tools.ToolDefinition, error) {
	rawName := t.Name
	taskRequired := t.Execution != nil && t.Execution.TaskSupport == "required"

	// Input schema: prefer the server-supplied shape; fall back to an
	// empty object schema so the harness accepts the call.
	var params losslessjson.Value
	if len(t.InputSchema) > 0 {
		parsed, err := losslessjson.Unmarshal(t.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("decode inputSchema for %q: %w", rawName, err)
		}
		params = parsed
	} else {
		params = map[string]any{}
	}

	def := &tools.ToolDefinition{
		Name:            publicName,
		Description:     t.Description,
		Parameters:      params,
		ConcurrencySafe: false, // MCP tools are not safe by default
		TimeoutMs:       int(cfg.ToolTimeout / time.Millisecond),
		Execute:         buildExecutor(gen, cfg, log, rawName, taskRequired),
		Render:          buildRenderer(rawName),
		VisibleTo:       cfg.VisibleTo,
	}
	return def, nil
}

// buildExecutor returns the Execute closure for one MCP tool. Calls
// tools/call with the raw MCP name (never the public name) and the
// JSON arguments; on `isError: true` throws so the runtime produces
// an isError result.
func buildExecutor(
	gen *generation,
	cfg supervisorConfig,
	log *slog.Logger,
	rawName string,
	taskRequired bool,
) func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
	return func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
		if taskRequired {
			return nil, fmt.Errorf("tool %q requires task-based execution, which this bridge does not support", rawName)
		}
		// args comes from the model's JSON arguments. The harness
		// guarantees it's an object; coerce defensively.
		argsObj := map[string]any{}
		if m, ok := args.(map[string]any); ok {
			for k, v := range m {
				argsObj[k] = v
			}
		}
		req := jsonrpcRequest{
			JSONRPC: "2.0",
			ID:      gen.sup.nextID.Add(1),
			Method:  "tools/call",
			Params: map[string]any{
				"name":      rawName,
				"arguments": argsObj,
			},
		}
		// Per-call timeout: clamp to cfg.ToolTimeout but also honor
		// ctx if the caller cancels earlier.
		callCtx, cancel := context.WithTimeout(ctx, cfg.ToolTimeout)
		defer cancel()
		resp, err := gen.request(callCtx, req)
		if err != nil {
			return nil, err
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("server error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		var result toolCallResult
		if err = json.Unmarshal(resp.Result, &result); err != nil {
			return nil, fmt.Errorf("decode tools/call result: %w", err)
		}

		// Legacy toolResult shape: render as a single text block.
		if len(result.Content) == 0 && len(result.ToolResult) > 0 {
			text := string(result.ToolResult)
			if result.IsError {
				return nil, errors.New(text)
			}
			return map[string]any{
				"content": []any{
					map[string]any{"type": "text", "text": text},
				},
			}, nil
		}

		// Modern content array.
		content, err := decodeContentBlocks(result.Content)
		if err != nil {
			return nil, err
		}
		text := projectText(content, rawName)
		if result.IsError {
			return nil, errors.New(text)
		}

		out := map[string]any{
			"content": contentToAny(content),
		}
		if len(result.StructuredContent) > 0 {
			var sc any
			if err := json.Unmarshal(result.StructuredContent, &sc); err == nil {
				out["structuredContent"] = sc
			}
		}
		return out, nil
	}
}

// buildRenderer returns the Render closure: convert the canonical
// McpResult value to model-visible content blocks (default: text).
func buildRenderer(rawName string) func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
	return func(_, value losslessjson.Value) ([]llm.ContentBlock, error) {
		m, ok := value.(map[string]any)
		if !ok {
			return []llm.ContentBlock{{Type: "text", Text: fmt.Sprintf("(%s returned no model-visible content)", rawName)}}, nil
		}
		raw, ok := m["content"]
		if !ok {
			return []llm.ContentBlock{{Type: "text", Text: fmt.Sprintf("(%s returned no model-visible content)", rawName)}}, nil
		}
		arr, ok := raw.([]any)
		if !ok {
			return []llm.ContentBlock{{Type: "text", Text: fmt.Sprintf("(%s returned no model-visible content)", rawName)}}, nil
		}
		parts := []string{}
		for _, item := range arr {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			t, _ := block["type"].(string)
			if t == "text" {
				tx, _ := block["text"].(string)
				parts = append(parts, tx)
				continue
			}
			parts = append(parts, fmt.Sprintf("[unsupported MCP content block: %s]", t))
		}
		if len(parts) == 0 {
			return []llm.ContentBlock{{Type: "text", Text: fmt.Sprintf("(%s returned no model-visible content)", rawName)}}, nil
		}
		return []llm.ContentBlock{{Type: "text", Text: strings.Join(parts, "\n")}}, nil
	}
}

// decodeContentBlocks normalizes each MCP content block from
// json.RawMessage into the typed mcpContentBlock we use internally.
func decodeContentBlocks(raws []json.RawMessage) ([]mcpContentBlock, error) {
	out := make([]mcpContentBlock, 0, len(raws))
	for i, raw := range raws {
		var b mcpContentBlock
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, fmt.Errorf("decode content[%d]: %w", i, err)
		}
		out = append(out, b)
	}
	return out, nil
}

// projectText renders the model-visible text representation of a list
// of content blocks. Image blocks produce a diagnostic text fallback;
// resource/audio/etc. produce explicit "[unsupported ...]" markers.
func projectText(blocks []mcpContentBlock, toolName string) string {
	parts := []string{}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			mediaType := b.MimeType
			if mediaType == "" {
				mediaType = "unknown media type"
			}
			parts = append(parts, fmt.Sprintf("[image unavailable: %s; raw image data remains available to programmatic callers]", mediaType))
		case "resource_link":
			if b.Name == "" || b.URI == "" {
				parts = append(parts, "[resource link unavailable: the MCP block is missing its name or URI]")
				continue
			}
			parts = append(parts, fmt.Sprintf("Resource link: %s (%s)", b.Name, b.URI))
		case "audio":
			mt := b.MimeType
			if mt == "" {
				mt = "unknown media type"
			}
			parts = append(parts, fmt.Sprintf("[audio result unsupported: %s; raw audio data remains available to programmatic callers]", mt))
		case "resource":
			parts = append(parts, "[embedded resource unsupported; raw resource data remains available to programmatic callers]")
		default:
			parts = append(parts, fmt.Sprintf("[unsupported MCP content type: %s]", b.Type))
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("(%s returned no model-visible content)", toolName)
	}
	return strings.Join(parts, "\n")
}

// contentToAny converts decoded content blocks into []any for the
// canonical value (losslessjson.Value = any; we use map[string]any).
func contentToAny(blocks []mcpContentBlock) []any {
	out := make([]any, 0, len(blocks))
	for _, b := range blocks {
		obj := map[string]any{"type": b.Type}
		if b.Text != "" {
			obj["text"] = b.Text
		}
		if b.MimeType != "" {
			obj["mimeType"] = b.MimeType
		}
		if b.Data != "" {
			obj["data"] = b.Data
		}
		if b.Name != "" {
			obj["name"] = b.Name
		}
		if b.URI != "" {
			obj["uri"] = b.URI
		}
		out = append(out, obj)
	}
	return out
}

// notifyHandler returns the supervisor's notification handler that
// triggers a re-sync on `notifications/tools/list_changed`. dsh
// parity: server-side change notifications enqueue a sync; the sync
// itself runs through the supervisor's syncQueue.
func notifyHandler(log *slog.Logger, serverName string, enqueueSync func()) func(jsonrpcResponse) {
	return func(resp jsonrpcResponse) {
		if resp.Method != "notifications/tools/list_changed" {
			log.Debug("mcp-client: ignoring notification", "method", resp.Method, "serverName", serverName)
			return
		}
		log.Info("mcp-client: tool list changed, re-syncing", "serverName", serverName)
		enqueueSync()
	}
}

// --- Generation helper extensions for syncTools ----------------------

// snapshotDisposers returns the current generation's tool disposers
// AND clears the map (so the next setTools call sees a fresh slate).
// Used during the swap phase to capture the previous generation
// before installing the new one.
func (g *generation) snapshotDisposers() map[string]func() {
	g.toolsMu.Lock()
	defer g.toolsMu.Unlock()
	out := g.toolsByName
	g.toolsByName = map[string]func(){}
	return out
}

// --- Image projection (Step 3 partial) ------------------------------
//
// dsh mcp-client/src/tools.ts prepareImageProjection decodes the
// image blocks, runs three-stage admission (attachments service +
// provider/model resolution + inputModalities check), and saves the
// bytes via store.Put. The projected ContentBlock list uses
// {type:"image", attachment:ImageAttachmentRef} on success, or a
// diagnostic text fallback on refusal.
//
// go-harness Step 3 wires the structural shape; the actual Put
// integration is gated on the attachment service being present in the
// cordis ctx (most deployments mount it). If the attachment service
// is absent, image blocks fall back to the diagnostic text path
// (consistent with dsh's "the model sees a clear diagnostic message
// instead of nothing").

// imageProjectionResult is the per-call projection Step 3 produces
// for image-bearing MCP results.
type imageProjectionResult struct {
	attachmentRefs []attachment.ImageAttachmentRef
	diagnostics    []string // text fallbacks per refused image
}

// projectImages decodes the image blocks in `blocks`, attempts to
// save them via the attachment store when one is mounted, and
// returns the per-image result. The caller (buildExecutor's render
// path) uses attachmentRefs for admitted images and diagnostics for
// refused ones.
//
// store may be nil; in that case every image produces a diagnostic
// text fallback.
func projectImages(
	ctx context.Context,
	blocks []mcpContentBlock,
	store attachment.Store,
) imageProjectionResult {
	result := imageProjectionResult{}
	for i, b := range blocks {
		if b.Type != "image" {
			continue
		}
		if !canonicalBase64(b.Data) {
			result.diagnostics = append(result.diagnostics,
				fmt.Sprintf("[image %d unavailable: data is not canonical base64]", i))
			continue
		}
		mt := attachment.MIME(b.MimeType)
		switch mt {
		case attachment.MimePNG, attachment.MimeJPEG, attachment.MimeWebP, attachment.MimeGIF:
		default:
			result.diagnostics = append(result.diagnostics,
				fmt.Sprintf("[image %d unavailable: declared media type %q is not PNG, JPEG, WebP, or GIF]", i, b.MimeType))
			continue
		}
		data, err := base64.StdEncoding.DecodeString(b.Data)
		if err != nil {
			result.diagnostics = append(result.diagnostics,
				fmt.Sprintf("[image %d unavailable: base64 decode failed: %v]", i, err))
			continue
		}
		// Round-trip check: re-encode and compare to reject aliases.
		if base64.StdEncoding.EncodeToString(data) != b.Data {
			result.diagnostics = append(result.diagnostics,
				fmt.Sprintf("[image %d unavailable: data is not canonical base64]", i))
			continue
		}
		if store == nil {
			result.diagnostics = append(result.diagnostics,
				fmt.Sprintf("[image %d unavailable: no attachment store mounted]", i))
			continue
		}
		ref, err := store.Put(ctx, attachment.EncodedImageAttachment{
			MediaType: mt,
			Data:      base64.StdEncoding.EncodeToString(data),
			Bytes:     len(data),
		})
		if err != nil {
			result.diagnostics = append(result.diagnostics,
				fmt.Sprintf("[image %d unavailable: durable storage rejected: %v]", i, err))
			continue
		}
		result.attachmentRefs = append(result.attachmentRefs, attachment.ImageAttachmentRef{
			AttachmentID: ref.ID,
			MediaType:    mt,
			Bytes:        len(data),
		})
	}
	return result
}

// imageAdmissionSnapshot returns true when the current route (provider
// + model) declares `image` input. The provider/model lookup is a
// future call site against `llm.resolveModelInfo`; Step 3 leaves this
// as a stub returning `true` (assume image-capable) so the projection
// code path is exercisable in tests.
//
