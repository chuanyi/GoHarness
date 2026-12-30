package mcpclient

// minimax-mcp integration tests.
//
// Scope: prove that go-harness's MCP bridge wires up against the real
// minimax MCP server's expected surface — specifically the `text_to_image`
// tool — without needing network or a live API key. The fake MCP server
// here mimics minimax-mcp's tools/list + tools/call wire shape verbatim:
//
//   - tool name           : `text_to_image`
//   - input schema        : {prompt (required), model, aspect_ratio, n,
//                            prompt_optimizer, output_directory}
//   - tools/call response : {content:[{type:"image", mimeType, data}]}
//                           for success; {isError:true, content:[text]}
//                           for failure.
//
// These tests guard two invariants the live integration depends on:
//
//   1. The public tool name exposed to the model is
//      `mcp__minimax__text_to_image` (dsh naming parity), so any agent
//      that has been taught the upstream name in prompts will find it.
//   2. The wire shape of the JSON-RPC `tools/call` payload sent to the
//      subprocess carries `name: "text_to_image"` (the RAW name) and an
//      `arguments` object — NOT the public name. This is the boundary
//      between go-harness' tool naming and minimax-mcp's namespace.
//
// Image projection (Step 3 path) is exercised against the
// fakeAttachmentStore already used by tools_test.go; it confirms the
// MIME check + canonical-base64 check + Put dispatch.
//
// TestMinimax_SubprocessSmoke additionally spawns the real
// `cmd/mock-mcp-minimax` binary via stdioTransport to prove the wire
// path works against an actual subprocess (the in-process fake above
// only exercises the request/response correlation, not the OS-level
// pipe handling).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go-harness/core/tools"
)

// 1x1 transparent PNG (89 bytes; canonical base64). Reused from
// tools_test.go's TestProjectImages_StoreAdmitted — duplicated here to
// keep the file self-contained for minimax-specific assertions.
const minimaxPngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNgAAIAAAUAAen6lJgAAAAASUVORK5CYII="

// minimaxTextToImageSchema is the JSON Schema minimax-mcp advertises for
// the `text_to_image` tool (https://platform.minimax.cn/docs/guides/mcp-guide).
// Mirrored verbatim so we know the harness parses it the same way.
const minimaxTextToImageSchema = `{
  "type": "object",
  "properties": {
    "prompt": {"type": "string", "description": "Prompt (≤1500 chars)"},
    "model": {"type": "string", "enum": ["image-01", "image-01-live"], "default": "image-01"},
    "aspect_ratio": {"type": "string", "enum": ["1:1","16:9","4:3","3:2","2:3","3:4","9:16","21:9"], "default": "1:1"},
    "n": {"type": "integer", "default": 1},
    "prompt_optimizer": {"type": "boolean", "default": true},
    "output_directory": {"type": "string"}
  },
  "required": ["prompt"]
}`

// newMinimaxTestServer builds a fake MCP server whose tools/list
// advertises minimax's `text_to_image` tool and whose tools/call
// returns an image content block with the bundled 1x1 PNG.
func newMinimaxTestServer(t *testing.T) *mcpTestServer {
	t.Helper()
	server := newMcpTestServer([]mcpTool{
		{
			Name:        "text_to_image",
			Description: "Generate an image from a prompt. Returns image content blocks.",
			InputSchema: json.RawMessage(minimaxTextToImageSchema),
		},
	})
	server.toolsCallHandler = func(rawName string, args map[string]any) toolCallResult {
		switch rawName {
		case "text_to_image":
			// Validate the model's prompt is present (this is the only
			// required field per the schema).
			prompt, _ := args["prompt"].(string)
			if strings.TrimSpace(prompt) == "" {
				return toolCallResult{
					IsError: true,
					Content: []json.RawMessage{
						json.RawMessage(`{"type":"text","text":"prompt is required"}`),
					},
				}
			}
			return toolCallResult{
				Content: []json.RawMessage{
					json.RawMessage(
						`{"type":"image","mimeType":"image/png","data":"` + minimaxPngBase64 + `"}`,
					),
				},
			}
		default:
			return toolCallResult{
				IsError: true,
				Content: []json.RawMessage{
					json.RawMessage(`{"type":"text","text":"unknown tool: ` + rawName + `"}`),
				},
			}
		}
	}
	return server
}

// TestMinimax_TextToImage_PublicName asserts the bridge derives
// `mcp__minimax__text_to_image` from (serverName=minimax, rawName=text_to_image).
// Models that have been taught the upstream tool name (text_to_image) need
// this exact public name on the wire to invoke it — and the public name
// must NOT be sent on tools/call (the raw name goes over instead).
func TestMinimax_TextToImage_PublicName(t *testing.T) {
	server := newMinimaxTestServer(t)
	cancel, done := startMcpTestServer(server)
	defer func() {
		cancel()
		_ = server.tr.Close()
		<-done
	}()

	gen := supervisorForTest(server.Transport()).newGeneration(server.Transport())
	_, rt := makeToolRuntime(t)

	cfg := supervisorConfig{
		ServerName:  "minimax",
		ToolTimeout: 5 * time.Second,
		Logger:      nopLogger(),
	}
	if err := syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}

	got := registeredNames(rt)
	if !got["mcp__minimax__text_to_image"] {
		names := make([]string, 0, len(got))
		for n := range got {
			names = append(names, n)
		}
		t.Fatalf("missing public name mcp__minimax__text_to_image; got %v", names)
	}
}

// TestMinimax_TextToImage_WireShape asserts the JSON-RPC payload sent
// over the transport uses the RAW tool name (`text_to_image`), not the
// public name. The minimax-mcp server dispatches on `params.name`, so a
// payload with `name: "mcp__minimax__text_to_image"` would 404.
func TestMinimax_TextToImage_WireShape(t *testing.T) {
	server := newMinimaxTestServer(t)
	cancel, done := startMcpTestServer(server)
	defer func() {
		cancel()
		_ = server.tr.Close()
		<-done
	}()

	gen := supervisorForTest(server.Transport()).newGeneration(server.Transport())
	_, rt := makeToolRuntime(t)

	cfg := supervisorConfig{
		ServerName:  "minimax",
		ToolTimeout: 5 * time.Second,
		Logger:      nopLogger(),
	}
	if err := syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}

	// Look up the registered tool by its public name and invoke.
	def, ok := rt.Get("mcp__minimax__text_to_image")
	if !ok {
		t.Fatalf("public name not registered")
	}

	args := map[string]any{
		"prompt":       "a red panda in a forest",
		"model":        "image-01",
		"aspect_ratio": "1:1",
		"n":            float64(1),
	}
	val, err := def.Execute(context.Background(), args, emptyRunContext())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if val == nil {
		t.Fatal("Execute returned nil value")
	}

	// Find the tools/call request in the request log.
	server.mu.Lock()
	defer server.mu.Unlock()
	var callReq *jsonrpcRequest
	for i := range server.requestLog {
		if server.requestLog[i].Method == "tools/call" {
			callReq = &server.requestLog[i]
			break
		}
	}
	if callReq == nil {
		t.Fatalf("no tools/call request captured; log=%+v", server.requestLog)
	}
	rawName, _ := callReq.Params.(map[string]any)["name"].(string)
	if rawName != "text_to_image" {
		t.Fatalf("tools/call.name: got %q want %q (raw MCP name, NOT public name)",
			rawName, "text_to_image")
	}
	gotArgs, _ := callReq.Params.(map[string]any)["arguments"].(map[string]any)
	if gotArgs == nil {
		t.Fatalf("tools/call.arguments is missing or wrong type; params=%+v", callReq.Params)
	}
	if gotArgs["prompt"] != "a red panda in a forest" {
		t.Fatalf("prompt: got %v", gotArgs["prompt"])
	}
	if gotArgs["model"] != "image-01" {
		t.Fatalf("model: got %v", gotArgs["model"])
	}
}

// TestMinimax_TextToImage_ImageProjection asserts the executor returns a
// canonical value containing the image content block, with the data
// preserved verbatim for programmatic consumers (the attachment store
// admission path takes it from there).
func TestMinimax_TextToImage_ImageProjection(t *testing.T) {
	server := newMinimaxTestServer(t)
	cancel, done := startMcpTestServer(server)
	defer func() {
		cancel()
		_ = server.tr.Close()
		<-done
	}()

	gen := supervisorForTest(server.Transport()).newGeneration(server.Transport())
	_, rt := makeToolRuntime(t)

	cfg := supervisorConfig{
		ServerName:  "minimax",
		ToolTimeout: 5 * time.Second,
		Logger:      nopLogger(),
	}
	if err := syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}
	def, ok := rt.Get("mcp__minimax__text_to_image")
	if !ok {
		t.Fatalf("public name not registered")
	}

	val, err := def.Execute(context.Background(), map[string]any{"prompt": "x"}, emptyRunContext())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("value not an object; got %T", val)
	}
	content, ok := m["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("content missing/empty; got %+v", m)
	}
	first, _ := content[0].(map[string]any)
	if first == nil {
		t.Fatalf("content[0] not an object; got %+v", content[0])
	}
	if first["type"] != "image" {
		t.Fatalf("content[0].type: got %v want \"image\"", first["type"])
	}
	if first["mimeType"] != "image/png" {
		t.Fatalf("content[0].mimeType: got %v want \"image/png\"", first["mimeType"])
	}
	data, _ := first["data"].(string)
	// Round-trip check: must be canonical base64 of a valid PNG.
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if len(decoded) == 0 {
		t.Fatal("decoded image is empty")
	}
	// PNG magic: 89 50 4E 47.
	if !(decoded[0] == 0x89 && decoded[1] == 'P' && decoded[2] == 'N' && decoded[3] == 'G') { //nolint:staticcheck // QF1001
		t.Fatalf("decoded bytes are not a PNG; first=% x", decoded[:8])
	}

	// And the projection path: with a real attachment store, projectImages
	// should admit this block (no diagnostic fallback).
	store := &fakeAttachmentStore{}
	proj := projectImages(context.Background(), []mcpContentBlock{
		{Type: "image", MimeType: "image/png", Data: data},
	}, store)
	if len(proj.diagnostics) != 0 {
		t.Fatalf("expected no diagnostics; got %v", proj.diagnostics)
	}
	if len(proj.attachmentRefs) != 1 {
		t.Fatalf("expected 1 attachment ref; got %d", len(proj.attachmentRefs))
	}
	if store.putCount.Load() != 1 {
		t.Fatalf("expected 1 Put; got %d", store.putCount.Load())
	}
}

// TestMinimax_TextToImage_IsError verifies the canonical error path:
// minimax returns isError:true on bad input, and our executor must
// surface it as a Go error (which the tool runtime then renders as an
// isError result). This is the path the model sees for failed calls.
func TestMinimax_TextToImage_IsError(t *testing.T) {
	server := newMinimaxTestServer(t)
	cancel, done := startMcpTestServer(server)
	defer func() {
		cancel()
		_ = server.tr.Close()
		<-done
	}()

	gen := supervisorForTest(server.Transport()).newGeneration(server.Transport())
	_, rt := makeToolRuntime(t)
	cfg := supervisorConfig{ServerName: "minimax", ToolTimeout: 5 * time.Second, Logger: nopLogger()}
	if err := syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}
	def, _ := rt.Get("mcp__minimax__text_to_image")

	// Empty prompt triggers isError:true.
	_, err := def.Execute(context.Background(), map[string]any{"prompt": ""}, emptyRunContext())
	if err == nil {
		t.Fatal("expected error for empty prompt")
	}
	if !strings.Contains(err.Error(), "prompt is required") {
		t.Fatalf("error message: got %q want substring %q", err.Error(), "prompt is required")
	}
}

// emptyRunContext is the minimal valid RunContext — the MCP executor
// doesn't touch it (no approval gate, no session-bound side effects), so
// we just need a non-nil value.
func emptyRunContext() tools.RunContext {
	return tools.RunContext{Signal: context.Background()}
}

// TestMinimax_SubprocessSmoke drives the full stdio transport against
// the real `mock-mcp-minimax` binary. It proves:
//
//   - NewStdioTransport can spawn the binary and pipe JSON-RPC frames.
//   - The supervisor's initialize handshake completes.
//   - syncTools discovers `text_to_image` and registers it under
//     `mcp__minimax__text_to_image`.
//   - A real tools/call round-trip returns an image content block that
//     survives canonical-base64 admission (projectImages put count = 1).
//
// This is the closest we can get to the live integration without
// hitting the minimax API. It also guards against accidental breakage
// of the stdio framing (read loop, EOF, newline handling) and against
// the supervisor's reconnect path when the subprocess stays healthy.
//
// The binary path is discovered at runtime; if it can't be built
// (no Go toolchain in the test env), the test is skipped.
func TestMinimax_SubprocessSmoke(t *testing.T) {
	bin := buildOrFindMockBinary(t)

	tr, err := NewStdioTransport(bin, nil, nil, "")
	if err != nil {
		t.Fatalf("spawn mock-mcp-minimax: %v", err)
	}
	defer tr.Close()

	// Drive the supervisor's initialize + tools/list by hand. We
	// can't go through supervisor.Start() here because the full
	// plugin Apply path requires a cordis ctx + tools service +
	// releaseServerName plumbing that's heavier than the smoke needs.
	gen := supervisorForTest(tr).newGeneration(tr)
	if err = gen.initialize(context.Background()); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	_, rt := makeToolRuntime(t)
	cfg := supervisorConfig{ServerName: "minimax", ToolTimeout: 5 * time.Second, Logger: nopLogger()}
	if err = syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}

	def, ok := rt.Get("mcp__minimax__text_to_image")
	if !ok {
		names := []string{}
		for _, s := range rt.List() {
			names = append(names, s.Name)
		}
		t.Fatalf("public name missing; registered: %v", names)
	}

	val, err := def.Execute(context.Background(),
		map[string]any{"prompt": "hello world", "model": "image-01"},
		emptyRunContext())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	m, _ := val.(map[string]any)
	content, _ := m["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("empty content; val=%+v", val)
	}
	first, _ := content[0].(map[string]any)
	if first["type"] != "image" || first["mimeType"] != "image/png" {
		t.Fatalf("unexpected content[0]: %+v", first)
	}
	data, _ := first["data"].(string)
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if !(len(decoded) >= 4 && decoded[0] == 0x89 && decoded[1] == 'P' && decoded[2] == 'N' && decoded[3] == 'G') { //nolint:staticcheck // QF1001
		t.Fatalf("decoded bytes are not a PNG; first=% x", decoded[:8])
	}

	// Project through the attachment store — same path as the live harness.
	store := &fakeAttachmentStore{}
	proj := projectImages(context.Background(),
		[]mcpContentBlock{{Type: "image", MimeType: "image/png", Data: data}},
		store)
	if len(proj.diagnostics) != 0 || len(proj.attachmentRefs) != 1 {
		t.Fatalf("projection failed: diag=%v refs=%v", proj.diagnostics, proj.attachmentRefs)
	}
	if store.putCount.Load() != 1 {
		t.Fatalf("expected 1 Put; got %d", store.putCount.Load())
	}
}

// buildOrFindMockBinary either builds `cmd/mock-mcp-minimax` to a temp
// path and returns that, or finds an existing binary at the canonical
// well-known path (Windows: %TEMP%\mock-mcp-minimax.exe). Skips the
// test if `go build` is unavailable.
func buildOrFindMockBinary(t *testing.T) string {
	t.Helper()
	candidates := mockMinimaxBinaryCandidates()
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	// Fall back to building from source. The module root is two
	// directories up from this test file (core/mcp-client → go-harness).
	// We assume `go` is on PATH (the developer machine and CI both
	// have it; runtime users running `go test ./core/mcp-client/...`
	// likewise).
	tmp, err := os.MkdirTemp("", "mock-mcp-minimax-*")
	if err != nil {
		t.Skipf("mkdir temp: %v", err)
	}
	out := tmp + "/mock-mcp-minimax"
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	moduleRoot, err := findModuleRoot()
	if err != nil {
		_ = os.RemoveAll(tmp)
		t.Skipf("locate module root: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", out, "./cmd/mock-mcp-minimax")
	cmd.Dir = moduleRoot
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(tmp)
		t.Skipf("go build mock-mcp-minimax: %v (set GOMOCK_MCP_MINIMAX_BIN to a prebuilt binary to skip)", err)
	}
	return out
}

// findModuleRoot walks up from this test file's directory until it
// finds go.mod. Used so the test's `go build ./cmd/...` resolves from
// the right package root, not the test's own directory.
func findModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for i := 0; i < 16; i++ {
		if _, err := os.Stat(dir + "/go.mod"); err == nil {
			return dir, nil
		}
		parent := dir + "/.."
		abs, err := filepath.Abs(parent)
		if err != nil {
			return "", err
		}
		if abs == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		dir = abs
	}
	return "", fmt.Errorf("go.mod not found within 16 levels")
}

func mockMinimaxBinaryCandidates() []string {
	if v := os.Getenv("GOMOCK_MCP_MINIMAX_BIN"); v != "" {
		return []string{v}
	}
	cands := []string{
		"./mock-mcp-minimax.exe",
		"./mock-mcp-minimax",
		"/tmp/mock-mcp-minimax.exe",
		"/tmp/mock-mcp-minimax",
	}
	return cands
}
