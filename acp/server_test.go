package acphost_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	acp "github.com/coder/acp-go-sdk"

	acphost "go-harness/acp"
	_ "go-harness/boot" // plugin registry (blank imports)
	sandboxlocal "go-harness/core/sandbox-local"
	systemprompt "go-harness/core/system-prompt"
)

// TestMain serves the sandbox runner re-exec (see tui/client tests).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "confine" {
		os.Exit(sandboxlocal.RunConfine(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// testYml mounts cordis.yml offline (mock model) plus the ACP server.
const testYml = `
- id: base
  include: cordis.yml
  patches:
    - id: webserver
      config: {host: 127.0.0.1, port: 0}
    - id: frontend-static
      disabled: true
    - id: mcp-minimax
      disabled: true
    - id: agent-default-model
      config: {provider: mock, model: mock-1}
- id: acp-server
  name: acp-server
`

// writeTestConfig copies cordis.yml next to a test config and returns its path.
func writeTestConfig(t *testing.T) string {
	t.Helper()
	return writeTestConfigWith(t, "")
}

// writeTestConfigWith appends acpConfig (YAML lines under the acp-server
// entry, e.g. "  config: {...}") to testYml.
func writeTestConfigWith(t *testing.T, acpConfig string) string {
	t.Helper()
	dir := t.TempDir()
	base, err := os.ReadFile(filepath.Join("..", "cordis.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cordis.yml"), base, 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cordis.acp.test.yml")
	if err := os.WriteFile(path, []byte(testYml+acpConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeClient is the ACP client side: it records updates and answers
// permission requests with the configured option.
type fakeClient struct {
	mu       sync.Mutex
	updates  []acp.SessionNotification
	asks     []acp.RequestPermissionRequest
	answer   string // option id to select ("" = canceled)
	changed  chan struct{}
	holdAsks bool // block permission requests until their ctx ends
}

func newFakeClient() *fakeClient {
	return &fakeClient{answer: "allow", changed: make(chan struct{}, 1)}
}

func (c *fakeClient) poke() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *fakeClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	c.mu.Lock()
	c.updates = append(c.updates, n)
	c.mu.Unlock()
	c.poke()
	return nil
}

func (c *fakeClient) RequestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	c.mu.Lock()
	c.asks = append(c.asks, p)
	answer, hold := c.answer, c.holdAsks
	c.mu.Unlock()
	c.poke()
	if hold {
		<-ctx.Done()
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	if answer == "" {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(acp.PermissionOptionId(answer))}, nil
}

func (c *fakeClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsReadTextFile)
}

func (c *fakeClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsWriteTextFile)
}

func (c *fakeClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalCreate)
}

func (c *fakeClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalKill)
}

func (c *fakeClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalOutput)
}

func (c *fakeClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalRelease)
}

func (c *fakeClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalWaitForExit)
}

// since returns the updates of one session from index i on.
func (c *fakeClient) since(sid acp.SessionId, i int) []acp.SessionUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []acp.SessionUpdate
	for _, n := range c.updates[i:] {
		if n.SessionId == sid {
			out = append(out, n.Update)
		}
	}
	return out
}

func (c *fakeClient) mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.updates)
}

func (c *fakeClient) askCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.asks)
}

func (c *fakeClient) wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !cond() {
		select {
		case <-c.changed:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// harness boots the plugin tree and connects a client to its ACP server.
type harness struct {
	ctx    *cordis.Context
	conn   *acp.ClientSideConnection
	client *fakeClient
	home   string
}

func bootACP(t *testing.T) *harness {
	t.Helper()
	return bootACPWith(t, t.TempDir(), "")
}

// bootACPWith boots on home with extra acp-server config (see
// writeTestConfigWith).
func bootACPWith(t *testing.T, home, acpConfig string) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("boots the full plugin tree")
	}
	t.Setenv("GOHARNESS_HOME", home)
	ctx := cordis.New()
	if err := loader.New(ctx).LoadFile(writeTestConfigWith(t, acpConfig)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctx.Dispose() })
	srv, ok := cordis.GetAs[*acphost.Server](ctx, acphost.ServiceName)
	if !ok {
		t.Fatal("acpServer not provided")
	}
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(c2sR, s2cW)
	}()
	fc := newFakeClient()
	conn := acp.NewClientSideConnection(fc, c2sW, s2cR)
	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cW.Close()
		select {
		case <-served:
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after the client closed")
		}
	})
	if _, err := conn.Initialize(context.Background(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	return &harness{ctx: ctx, conn: conn, client: fc, home: home}
}

func (h *harness) newSession(t *testing.T, servers []acp.McpServer, meta map[string]any) acp.SessionId {
	t.Helper()
	if servers == nil {
		servers = []acp.McpServer{}
	}
	res, err := h.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: t.TempDir(), McpServers: servers, Meta: meta})
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	return res.SessionId
}

func (h *harness) prompt(t *testing.T, sid acp.SessionId, text string) acp.PromptResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := h.conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
	if err != nil {
		t.Fatalf("session/prompt %q: %v", text, err)
	}
	return res
}

func messageText(us []acp.SessionUpdate) string {
	var b strings.Builder
	for _, u := range us {
		if u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil {
			b.WriteString(u.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
}

func toolStarts(us []acp.SessionUpdate) []*acp.SessionUpdateToolCall {
	var out []*acp.SessionUpdateToolCall
	for _, u := range us {
		if u.ToolCall != nil {
			out = append(out, u.ToolCall)
		}
	}
	return out
}

func toolEnd(us []acp.SessionUpdate, id acp.ToolCallId) *acp.SessionToolCallUpdate {
	for _, u := range us {
		if u := u.ToolCallUpdate; u != nil && u.ToolCallId == id && u.Status != nil &&
			(*u.Status == acp.ToolCallStatusCompleted || *u.Status == acp.ToolCallStatusFailed) {
			return u
		}
	}
	return nil
}

func TestInitializeAdvertises(t *testing.T) {
	h := bootACP(t)
	res, err := h.conn.Initialize(context.Background(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil {
		t.Fatal(err)
	}
	if !res.AgentCapabilities.LoadSession || !res.AgentCapabilities.McpCapabilities.Http {
		t.Fatalf("capabilities = %+v", res.AgentCapabilities)
	}
	if res.AgentInfo == nil || res.AgentInfo.Name != "go-harness" {
		t.Fatalf("agentInfo = %+v", res.AgentInfo)
	}
}

func TestPromptStreamsTextAndEnds(t *testing.T) {
	h := bootACP(t)
	sid := h.newSession(t, nil, nil)
	at := h.client.mark()
	res := h.prompt(t, sid, "你好")
	if res.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("stopReason = %q", res.StopReason)
	}
	if got := messageText(h.client.since(sid, at)); !strings.Contains(got, "我收到了：你好") {
		t.Fatalf("agent message = %q", got)
	}
	// The next turn reports only its own text.
	at = h.client.mark()
	h.prompt(t, sid, "第二轮")
	if got := messageText(h.client.since(sid, at)); strings.Contains(got, "你好") || !strings.Contains(got, "第二轮") {
		t.Fatalf("second turn message = %q", got)
	}
}

func TestPlanFromTodos(t *testing.T) {
	h := bootACP(t)
	sid := h.newSession(t, nil, nil)
	at := h.client.mark()
	h.prompt(t, sid, "帮我加一个待办：写周报")
	var plan *acp.SessionUpdatePlan
	for _, u := range h.client.since(sid, at) {
		if u.Plan != nil {
			plan = u.Plan
		}
	}
	if plan == nil || len(plan.Entries) == 0 || !strings.Contains(plan.Entries[0].Content, "写周报") {
		t.Fatalf("plan = %+v", plan)
	}
	starts := toolStarts(h.client.since(sid, at))
	if len(starts) == 0 || starts[0].Kind != acp.ToolKindThink || starts[0].Meta["toolName"] != "todo_write" {
		t.Fatalf("tool starts = %+v", starts)
	}
	if end := toolEnd(h.client.since(sid, at), starts[0].ToolCallId); end == nil || *end.Status != acp.ToolCallStatusCompleted {
		t.Fatalf("todo_write end = %+v", end)
	}
}

// mcpServer is a minimal streamable-HTTP MCP server with one tool.
type mcpServer struct {
	mu    sync.Mutex
	calls []string // send_message text arguments
	auth  []string
}

func (m *mcpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.auth = append(m.auth, r.Header.Get("Authorization"))
	m.mu.Unlock()
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "fake-tagd", "version": "1"}}
	case "tools/list":
		result = map[string]any{"tools": []any{map[string]any{
			"name": "send_message", "description": "post a chat message",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}}},
		}}}
	case "tools/call":
		var p struct {
			Arguments struct {
				Text string `json:"text"`
			} `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		m.mu.Lock()
		m.calls = append(m.calls, p.Arguments.Text)
		m.mu.Unlock()
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "sent"}}}
	default:
		result = map[string]any{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func (m *mcpServer) sent() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

func TestMCPServerAndSystemPromptPerSession(t *testing.T) {
	h := bootACP(t)
	fake := &mcpServer{}
	hs := httptest.NewServer(fake)
	t.Cleanup(hs.Close)
	servers := []acp.McpServer{{Http: &acp.McpServerHttpInline{Type: "http", Name: "tagd", Url: hs.URL + "/mcp",
		Headers: []acp.HttpHeader{{Name: "Authorization", Value: "Bearer ta_secret"}}}}}
	sid := h.newSession(t, servers, map[string]any{"systemPrompt": "You are @robo in a chat workspace."})
	other := h.newSession(t, nil, nil)

	sp, _ := cordis.GetAs[*systemprompt.SystemPrompt](h.ctx, "systemPrompt")
	if text, _ := sp.AssembleFor(string(sid)); !strings.Contains(text, "You are @robo") {
		t.Fatalf("session prompt lacks the client's system prompt:\n%s", text)
	}
	if text, _ := sp.AssembleFor(string(other)); strings.Contains(text, "@robo") {
		t.Fatal("the client's system prompt leaked into another session")
	}

	at := h.client.mark()
	h.prompt(t, sid, `mocktool mcp__tagd__send_message {"target":"msg:1","text":"hello chat"}`)
	us := h.client.since(sid, at)
	starts := toolStarts(us)
	if len(starts) != 1 || starts[0].Meta["toolName"] != "mcp__tagd__send_message" {
		t.Fatalf("tool starts = %+v", starts)
	}
	if end := toolEnd(us, starts[0].ToolCallId); end == nil || *end.Status != acp.ToolCallStatusCompleted {
		t.Fatalf("send_message end = %+v", end)
	}
	if got := fake.sent(); len(got) != 1 || got[0] != "hello chat" {
		t.Fatalf("MCP calls = %v", got)
	}
	for _, a := range fake.auth {
		if a != "Bearer ta_secret" {
			t.Fatalf("MCP request auth = %q", a)
		}
	}

	// The other session did not ask for the server: its tools are hidden.
	at = h.client.mark()
	h.prompt(t, other, `mocktool mcp__tagd__send_message {"target":"msg:1","text":"leak"}`)
	us = h.client.since(other, at)
	starts = toolStarts(us)
	if len(starts) != 1 {
		t.Fatalf("other session tool starts = %+v", starts)
	}
	if end := toolEnd(us, starts[0].ToolCallId); end == nil || *end.Status != acp.ToolCallStatusFailed {
		t.Fatalf("hidden tool should fail, end = %+v", end)
	}
	if got := fake.sent(); len(got) != 1 {
		t.Fatalf("hidden tool reached the server: %v", got)
	}
}

func TestMCPServerUnreachableFailsNewSession(t *testing.T) {
	h := bootACP(t)
	hs := httptest.NewServer(http.NotFoundHandler())
	hs.Close() // nothing listens there now
	_, err := h.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acp.McpServer{
		{Http: &acp.McpServerHttpInline{Type: "http", Name: "tagd", Url: hs.URL + "/mcp", Headers: []acp.HttpHeader{}}}}})
	if err == nil {
		t.Fatal("session/new succeeded without its MCP server")
	}
}

func TestApprovalAllowAndReject(t *testing.T) {
	h := bootACP(t)
	sid := h.newSession(t, nil, nil)

	at := h.client.mark()
	h.prompt(t, sid, "执行")
	if h.client.askCount() != 1 {
		t.Fatalf("permission requests = %d", h.client.askCount())
	}
	h.client.mu.Lock()
	ask := h.client.asks[0]
	h.client.mu.Unlock()
	if ask.ToolCall.Meta["toolName"] != "bash" || ask.ToolCall.RawInput == nil {
		t.Fatalf("permission tool call = %+v", ask.ToolCall)
	}
	if !strings.Contains(string(mustJSON(t, ask.ToolCall.RawInput)), "mock-bash-ok") {
		t.Fatalf("raw input = %v", ask.ToolCall.RawInput)
	}
	us := h.client.since(sid, at)
	if end := toolEnd(us, ask.ToolCall.ToolCallId); end == nil || *end.Status != acp.ToolCallStatusCompleted {
		t.Fatalf("approved bash end = %+v", end)
	}

	h.client.mu.Lock()
	h.client.answer = "reject"
	h.client.mu.Unlock()
	at = h.client.mark()
	h.prompt(t, sid, "再执行一次")
	if h.client.askCount() != 2 {
		t.Fatalf("permission requests = %d", h.client.askCount())
	}
	h.client.mu.Lock()
	ask = h.client.asks[1]
	h.client.mu.Unlock()
	us = h.client.since(sid, at)
	if end := toolEnd(us, ask.ToolCall.ToolCallId); end == nil || *end.Status != acp.ToolCallStatusFailed {
		t.Fatalf("rejected bash end = %+v", end)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCancelEndsPrompt(t *testing.T) {
	h := bootACP(t)
	sid := h.newSession(t, nil, nil)
	done := make(chan acp.PromptResponse, 1)
	go func() {
		res, err := h.conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("mockdelay 20000 slow")}})
		if err != nil {
			t.Errorf("prompt: %v", err)
		}
		done <- res
	}()
	time.Sleep(800 * time.Millisecond)
	if err := h.conn.Cancel(context.Background(), acp.CancelNotification{SessionId: sid}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.StopReason != acp.StopReasonCancelled {
			t.Fatalf("stopReason = %q", res.StopReason)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("canceled prompt did not end")
	}
	// The session takes the next prompt.
	if res := h.prompt(t, sid, "之后"); res.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("after cancel stopReason = %q", res.StopReason)
	}
}

// TestPermissionPresetAppliesOnNewAndLoad: with permissionPreset
// danger-full-access bash runs unasked, also in a session created under
// the default preset and loaded by a later process.
func TestPermissionPresetAppliesOnNewAndLoad(t *testing.T) {
	const full = "  config: {permissionPreset: danger-full-access}\n"
	home := t.TempDir()
	h1 := bootACPWith(t, home, "")
	old := h1.newSession(t, nil, nil)
	h1.prompt(t, old, "执行")
	if h1.client.askCount() != 1 {
		t.Fatalf("default preset: permission requests = %d", h1.client.askCount())
	}
	_ = h1.ctx.Dispose()

	h2 := bootACPWith(t, home, full)
	fresh := h2.newSession(t, nil, nil)
	at := h2.client.mark()
	h2.prompt(t, fresh, "执行")
	if !bashCompleted(h2.client.since(fresh, at)) {
		t.Fatalf("new session bash did not complete: %+v", h2.client.since(fresh, at))
	}
	if _, err := h2.conn.LoadSession(context.Background(), acp.LoadSessionRequest{SessionId: old, Cwd: t.TempDir(), McpServers: []acp.McpServer{}}); err != nil {
		t.Fatalf("session/load: %v", err)
	}
	at = h2.client.mark()
	h2.prompt(t, old, "再执行一次")
	if !bashCompleted(h2.client.since(old, at)) {
		t.Fatalf("loaded session bash did not complete: %+v", h2.client.since(old, at))
	}
	if n := h2.client.askCount(); n != 0 {
		t.Fatalf("full access: permission requests = %d", n)
	}
}

func bashCompleted(us []acp.SessionUpdate) bool {
	for _, c := range toolStarts(us) {
		if c.Meta["toolName"] == "bash" {
			end := toolEnd(us, c.ToolCallId)
			return end != nil && *end.Status == acp.ToolCallStatusCompleted
		}
	}
	return false
}

func TestCancelAnswersPendingPermission(t *testing.T) {
	h := bootACP(t)
	h.client.holdAsks = true
	sid := h.newSession(t, nil, nil)
	done := make(chan acp.PromptResponse, 1)
	go func() {
		res, _ := h.conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("执行")}})
		done <- res
	}()
	h.client.wait(t, "permission request", func() bool { return h.client.askCount() == 1 })
	if err := h.conn.Cancel(context.Background(), acp.CancelNotification{SessionId: sid}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.StopReason != acp.StopReasonCancelled {
			t.Fatalf("stopReason = %q", res.StopReason)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("prompt waiting on a permission did not end on cancel")
	}
}

func TestLoadSessionReplaysAndContinues(t *testing.T) {
	h := bootACP(t)
	sid := h.newSession(t, nil, nil)
	h.prompt(t, sid, "第一句话")

	at := h.client.mark()
	if _, err := h.conn.LoadSession(context.Background(), acp.LoadSessionRequest{SessionId: sid, Cwd: t.TempDir(), McpServers: []acp.McpServer{}}); err != nil {
		t.Fatalf("session/load: %v", err)
	}
	us := h.client.since(sid, at)
	var user, agent bool
	for _, u := range us {
		if u.UserMessageChunk != nil && u.UserMessageChunk.Content.Text != nil && u.UserMessageChunk.Content.Text.Text == "第一句话" {
			user = true
		}
		if u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil && strings.Contains(u.AgentMessageChunk.Content.Text.Text, "第一句话") {
			agent = true
		}
	}
	if !user || !agent {
		t.Fatalf("replay user=%v agent=%v: %+v", user, agent, us)
	}
	at = h.client.mark()
	h.prompt(t, sid, "第二句话")
	if got := messageText(h.client.since(sid, at)); !strings.Contains(got, "第二句话") {
		t.Fatalf("after load message = %q", got)
	}

	if _, err := h.conn.LoadSession(context.Background(), acp.LoadSessionRequest{SessionId: "session-nope", Cwd: t.TempDir(), McpServers: []acp.McpServer{}}); err == nil {
		t.Fatal("loading an unknown session succeeded")
	}
}

func TestModelMeta(t *testing.T) {
	h := bootACP(t)
	if _, err := h.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acp.McpServer{},
		Meta: map[string]any{"model": "mock/mock-1"}}); err != nil {
		t.Fatalf("provider/model: %v", err)
	}
	if _, err := h.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acp.McpServer{},
		Meta: map[string]any{"model": "no-such-model"}}); err == nil {
		t.Fatal("an unknown model was accepted")
	}
}
