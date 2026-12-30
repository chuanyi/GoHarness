package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/attachment"
	"go-harness/core/tools"
)

// mcpTestServer is a fake MCP server that drives a fakeTransport
// with scripted responses. Tests build one of these, register the
// tool list it should return, and let the supervisor's request loop
// drive tools/list and tools/call through it.
type mcpTestServer struct {
	mu         sync.Mutex
	tools      []mcpTool
	tr         *fakeTransport
	cursorOnce bool // emit nextCursor once for pagination test

	// toolsCallHandler returns the result for a tools/call with the
	// given (rawName, args). Default if nil: return one text block
	// echoing the args.
	toolsCallHandler func(rawName string, args map[string]any) toolCallResult

	// requestLog captures every (method, id, params) for assertions.
	requestLog []jsonrpcRequest
}

func newMcpTestServer(toolsList []mcpTool) *mcpTestServer {
	return &mcpTestServer{
		tools: toolsList,
		tr:    newFakeTransport(),
	}
}

func (s *mcpTestServer) Transport() Transport { return s.tr }

func (s *mcpTestServer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.tr.done:
			return
		case raw, ok := <-s.tr.out:
			if !ok {
				return
			}
			var req jsonrpcRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				continue
			}
			s.mu.Lock()
			s.requestLog = append(s.requestLog, req)
			s.mu.Unlock()
			switch req.Method {
			case "initialize":
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-06-18",
						"serverInfo":      map[string]any{"name": "fake", "version": "0"},
						"capabilities":    map[string]any{},
					},
				}
				s.respond(resp)
			case "notifications/initialized":
				// No reply.
			case "tools/list":
				s.respond(s.toolsListResponse(req))
			case "tools/call":
				s.respond(s.toolsCallResponse(req))
			default:
				// Unknown method: JSON-RPC error.
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32601, "message": "method not found: " + req.Method},
				}
				s.respond(resp)
			}
		}
	}
}

func (s *mcpTestServer) respond(payload map[string]any) {
	out, _ := json.Marshal(payload)
	select {
	case s.tr.in <- out:
	case <-s.tr.done:
	}
}

func (s *mcpTestServer) toolsListResponse(req jsonrpcRequest) map[string]any {
	if s.cursorOnce {
		s.cursorOnce = false
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"tools":      s.tools[:1],
				"nextCursor": "cursor-page-2",
			},
		}
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result": map[string]any{
			"tools": s.tools,
		},
	}
}

func (s *mcpTestServer) toolsCallResponse(req jsonrpcRequest) map[string]any {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	_ = json.Unmarshal(mustMarshal(req.Params), &params)
	if s.toolsCallHandler != nil {
		result := s.toolsCallHandler(params.Name, params.Arguments)
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		}
	}
	// Default: echo args as a single text block.
	text := "called " + params.Name
	if len(params.Arguments) > 0 {
		b, _ := json.Marshal(params.Arguments)
		text += " " + string(b)
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result": toolCallResult{
			Content: []json.RawMessage{json.RawMessage(
				`{"type":"text","text":` + strconvQuote(text) + `}`,
			)},
		},
	}
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// strconvQuote returns a JSON-encoded string (with surrounding quotes).
// We avoid importing strconv for one call.
func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// startMcpTestServer spins up the fake MCP server goroutine.
func startMcpTestServer(s *mcpTestServer) (context.CancelFunc, chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.run(ctx)
	}()
	return cancel, done
}

// makeToolRuntime builds a ToolRuntime + cordis ctx so syncTools can
// call Register. The cordis ctx is unused at runtime (the runtime's
// own ctx field is what the change-event emits on); we just need
// something concrete.
func makeToolRuntime(t *testing.T) (*cordis.Context, *tools.ToolRuntime) {
	t.Helper()
	ctx := cordis.New()
	return ctx, tools.NewRuntime(ctx)
}

// registeredNames extracts the public name set from a ToolRuntime.
func registeredNames(rt *tools.ToolRuntime) map[string]bool {
	out := map[string]bool{}
	for _, s := range rt.List() {
		out[s.Name] = true
	}
	return out
}

// --- syncTools tests -------------------------------------------------

func TestSyncTools_RegistersDiscoveredTools(t *testing.T) {
	skipIfNoShell(t)
	server := newMcpTestServer([]mcpTool{
		{Name: "echo", Description: "echoes input", InputSchema: json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}}}`)},
		{Name: "noop", Description: "does nothing"},
	})
	cancel, done := startMcpTestServer(server)
	defer func() {
		cancel()
		_ = server.tr.Close()
		<-done
	}()

	gen := supervisorForTest(server.Transport()).newGeneration(server.Transport())
	_, rt := makeToolRuntime(t)

	cfg := supervisorConfig{
		ServerName:  "test",
		ToolTimeout: 30 * time.Second,
		Logger:      nopLogger(),
	}
	if err := syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}

	got := registeredNames(rt)
	if len(got) != 2 {
		t.Fatalf("expected 2 tools registered; got %d (%v)", len(got), got)
	}
	if !got["mcp__test__echo"] {
		t.Fatalf("missing mcp__test__echo; got %v", got)
	}
	if !got["mcp__test__noop"] {
		t.Fatalf("missing mcp__test__noop; got %v", got)
	}
}

func TestSyncTools_RegistrationConflictRollsBack(t *testing.T) {
	skipIfNoShell(t)
	server := newMcpTestServer([]mcpTool{
		{Name: "alpha"},
		{Name: "beta"},
	})
	cancel, done := startMcpTestServer(server)
	defer func() {
		cancel()
		_ = server.tr.Close()
		<-done
	}()

	gen := supervisorForTest(server.Transport()).newGeneration(server.Transport())
	_, rt := makeToolRuntime(t)
	// Pre-register a conflicting public name so Register of
	// mcp__test__beta fails.
	_, _ = rt.Register(&tools.ToolDefinition{Name: "mcp__test__beta", Description: "pre-existing"})

	cfg := supervisorConfig{ServerName: "test", ToolTimeout: time.Second, Logger: nopLogger()}
	err := syncTools(context.Background(), gen, rt, cfg, nopLogger())
	if err == nil {
		t.Fatalf("expected registration conflict error")
	}
	got := registeredNames(rt)
	if got["mcp__test__alpha"] {
		t.Fatalf("alpha should have been rolled back; got %v", got)
	}
	if !got["mcp__test__beta"] {
		t.Fatalf("pre-existing beta disappeared; got %v", got)
	}
}

func TestSyncTools_PaginationDrainsAllPages(t *testing.T) {
	skipIfNoShell(t)
	// Two-page server: page 1 returns [page1-tool] + nextCursor, page 2
	// returns [page2-tool] with no cursor. We use a handcrafted fake
	// to drive the response shape precisely.
	tr := newFakeTransport()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		for raw := range tr.out {
			var req jsonrpcRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				continue
			}
			switch req.Method {
			case "initialize":
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"protocolVersion": "2025-06-18"},
				}
				out, _ := json.Marshal(resp)
				select {
				case tr.in <- out:
				case <-tr.done:
					return
				}
			case "tools/list":
				var params struct {
					Cursor string `json:"cursor"`
				}
				_ = json.Unmarshal(mustMarshal(req.Params), &params)
				var pageTools []mcpTool
				var nextCursor string
				if params.Cursor == "" {
					pageTools = []mcpTool{{Name: "page1-tool"}}
					nextCursor = "page-2"
				} else {
					pageTools = []mcpTool{{Name: "page2-tool"}}
				}
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools":      pageTools,
						"nextCursor": nextCursor,
					},
				}
				out, _ := json.Marshal(resp)
				select {
				case tr.in <- out:
				case <-tr.done:
					return
				}
			}
		}
	}()
	defer tr.Close()

	gen := supervisorForTest(tr).newGeneration(tr)
	_, rt := makeToolRuntime(t)

	cfg := supervisorConfig{ServerName: "test", ToolTimeout: time.Second, Logger: nopLogger()}
	if err := syncTools(context.Background(), gen, rt, cfg, nopLogger()); err != nil {
		t.Fatalf("syncTools: %v", err)
	}
	got := registeredNames(rt)
	if !got["mcp__test__page1-tool"] {
		t.Fatalf("missing page1-tool; got %v", got)
	}
	if !got["mcp__test__page2-tool"] {
		t.Fatalf("missing page2-tool; got %v", got)
	}
}

func TestSyncTools_RepeatedCursorRejected(t *testing.T) {
	skipIfNoShell(t)
	// A server that always returns the same nextCursor forces
	// syncTools into the repeated-cursor guard. We bypass
	// mcpTestServer for this case because the default driver is too
	// convenient; we wire a handcrafted fake instead.
	tr := newFakeTransport()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		var calls int
		for raw := range tr.out {
			var req jsonrpcRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				continue
			}
			if req.Method == "initialize" {
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-06-18",
					},
				}
				out, _ := json.Marshal(resp)
				select {
				case tr.in <- out:
				case <-tr.done:
					return
				}
				continue
			}
			if req.Method == "tools/list" {
				calls++
				var params struct {
					Cursor string `json:"cursor"`
				}
				_ = json.Unmarshal(mustMarshal(req.Params), &params)
				// First page has a unique tool; second page also has
				// a unique tool (different from page 1) but the same
				// nextCursor — that triggers the repeated-cursor guard
				// rather than the duplicate-tool guard.
				var tools []mcpTool
				if params.Cursor == "" {
					tools = []mcpTool{{Name: "page1-only"}}
				} else {
					tools = []mcpTool{{Name: "page2-only"}}
				}
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools":      tools,
						"nextCursor": "loop-cursor",
					},
				}
				out, _ := json.Marshal(resp)
				select {
				case tr.in <- out:
				case <-tr.done:
					return
				}
			}
		}
	}()
	defer tr.Close()

	gen := supervisorForTest(tr).newGeneration(tr)
	_, rt := makeToolRuntime(t)

	cfg := supervisorConfig{ServerName: "test", ToolTimeout: time.Second, Logger: nopLogger()}
	err := syncTools(context.Background(), gen, rt, cfg, nopLogger())
	if err == nil {
		t.Fatalf("expected repeated-cursor error")
	}
	if !strings.Contains(err.Error(), "repeated a tools/list continuation cursor") {
		t.Fatalf("wrong error: %v", err)
	}
}

// (Override the server's response shape via field assignment.)
// toolsListResponse is a func on the server; we add it as a field
// below via a small struct extension.
//
// To keep the diff small, we instead drive the pagination test by
// using cursorOnce plus a custom handler inline above; the override
// via field below is intentionally avoided.

// --- Image projection tests ------------------------------------------

func TestProjectImages_NoStore(t *testing.T) {
	// Without a store every image becomes a diagnostic text fallback.
	blocks := []mcpContentBlock{
		{Type: "image", MimeType: "image/png", Data: "AAAA"}, // valid canonical base64
	}
	got := projectImages(context.Background(), blocks, nil)
	if len(got.attachmentRefs) != 0 {
		t.Fatalf("expected no admitted refs; got %d", len(got.attachmentRefs))
	}
	if len(got.diagnostics) != 1 {
		t.Fatalf("expected one diagnostic; got %v", got.diagnostics)
	}
}

func TestProjectImages_BadBase64(t *testing.T) {
	blocks := []mcpContentBlock{
		{Type: "image", MimeType: "image/png", Data: "not base64!"},
	}
	got := projectImages(context.Background(), blocks, nil)
	if len(got.diagnostics) != 1 || !strings.Contains(got.diagnostics[0], "not canonical base64") {
		t.Fatalf("expected base64 diagnostic; got %v", got.diagnostics)
	}
}

func TestProjectImages_BadMimeType(t *testing.T) {
	// 1x1 transparent PNG encoded below for "good base64" sanity check.
	blocks := []mcpContentBlock{
		{Type: "image", MimeType: "application/octet-stream", Data: "AAAA"},
	}
	got := projectImages(context.Background(), blocks, nil)
	if len(got.diagnostics) != 1 || !strings.Contains(got.diagnostics[0], "not PNG") {
		t.Fatalf("expected mime diagnostic; got %v", got.diagnostics)
	}
}

func TestProjectImages_StoreAdmitted(t *testing.T) {
	// 1x1 transparent PNG (89 bytes).
	const pngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNgAAIAAAUAAen6lJgAAAAASUVORK5CYII="
	store := &fakeAttachmentStore{}
	blocks := []mcpContentBlock{
		{Type: "image", MimeType: "image/png", Data: pngBase64},
	}
	got := projectImages(context.Background(), blocks, store)
	if len(got.diagnostics) != 0 {
		t.Fatalf("expected no diagnostics; got %v", got.diagnostics)
	}
	if len(got.attachmentRefs) != 1 {
		t.Fatalf("expected 1 ref; got %d", len(got.attachmentRefs))
	}
	if store.putCount.Load() != 1 {
		t.Fatalf("expected 1 Put; got %d", store.putCount.Load())
	}
}

func TestProjectImages_StoreRejects(t *testing.T) {
	const pngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNgAAIAAAUAAen6lJgAAAAASUVORK5CYII="
	store := &fakeAttachmentStore{reject: true}
	blocks := []mcpContentBlock{
		{Type: "image", MimeType: "image/png", Data: pngBase64},
	}
	got := projectImages(context.Background(), blocks, store)
	if len(got.diagnostics) != 1 || !strings.Contains(got.diagnostics[0], "durable storage rejected") {
		t.Fatalf("expected store-rejected diagnostic; got %v", got.diagnostics)
	}
}

func TestCanonicalBase64(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"AAAA", true},
		{"AAA=", true}, // 4 chars total; one pad
		{"AAAAA", false},
		{"AAA*", false}, // '*' not in alphabet
		{"AA==", true},  // 4 chars total; two pads
		{"AAAA====", false},
	}
	for _, c := range cases {
		if got := canonicalBase64(c.in); got != c.want {
			t.Errorf("canonicalBase64(%q)=%v want %v", c.in, got, c.want)
		}
	}
}

// --- Helpers ---------------------------------------------------------

// supervisorForTest is a tiny helper that creates a supervisor with
// all-default settings for in-process tests. Reuses connection.go's
// newSupervisor.
func supervisorForTest(_ Transport) *supervisor {
	return newSupervisor(supervisorConfig{
		ServerName:  "test",
		ToolTimeout: 5 * time.Second,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, nil)
}

// fakeAttachmentStore is a minimal in-memory attachment.Store for
// the image projection tests. Only Put is exercised; the other
// methods return zero values.
type fakeAttachmentStore struct {
	mu       sync.Mutex
	next     int
	putCount atomic.Int32
	reject   bool
}

func (f *fakeAttachmentStore) Put(_ context.Context, _ attachment.EncodedImageAttachment) (attachment.AttachmentRef, error) {
	if f.reject {
		return attachment.AttachmentRef{}, errors.New("test: store rejects")
	}
	f.putCount.Add(1)
	f.mu.Lock()
	f.next++
	idx := f.next
	f.mu.Unlock()
	return attachment.AttachmentRef{Kind: attachment.KindImage, ID: "fake-hash-" + itoa(idx)}, nil
}

func (f *fakeAttachmentStore) Resolve(_ context.Context, _ attachment.AttachmentRef) (attachment.ImageBlock, error) {
	return attachment.ImageBlock{}, nil
}

func (f *fakeAttachmentStore) ReadBytes(_ context.Context, _ attachment.AttachmentRef) ([]byte, attachment.MIME, error) {
	return nil, "", nil
}

func (f *fakeAttachmentStore) List(_ context.Context) []attachment.AttachmentRef {
	return nil
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	bp := len(b)
	for i > 0 {
		bp--
		b[bp] = byte('0' + i%10)
		i /= 10
	}
	out := string(b[bp:])
	if neg {
		return "-" + out
	}
	return out
}

// skipIfNoShell — declared in connection_test.go; reused here.
