package mcpclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/mcp-client/testmockserver"
	mcpresources "go-harness/core/mcp-resources"
	"go-harness/core/tools"
)

// serveMock answers every request on tr with the full echo mock server
// (tools, resources, instructions).
func serveMock(t *testing.T, tr *fakeTransport) {
	t.Helper()
	go func() {
		for {
			select {
			case <-tr.done:
				return
			case raw := <-tr.out:
				var req testmockserver.Request
				if json.Unmarshal(raw, &req) != nil {
					continue
				}
				resp := testmockserver.EchoHandler{}.Handle(req)
				if resp == nil {
					continue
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
}

func startMockSupervisor(t *testing.T) *supervisor {
	t.Helper()
	tr := newFakeTransport()
	serveMock(t, tr)
	s := newSupervisor(supervisorConfig{
		ServerName: "echo", ToolTimeout: 5 * time.Second,
		Policy: ReconnectDefaults.AsResolved(), Logger: nopLogger(),
	}, nil)
	select {
	case got := <-s.Start(context.Background(), func(context.Context) (Transport, error) { return tr, nil }):
		if got.Err != nil {
			t.Fatalf("start: %v", got.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ready did not settle")
	}
	t.Cleanup(s.Dispose)
	return s
}

func TestResourceProviderOperations(t *testing.T) {
	s := startMockSupervisor(t)
	if s.Instructions() != testmockserver.EchoInstructions {
		t.Fatalf("instructions = %q", s.Instructions())
	}
	p := resourceProvider{sup: s}
	ctx := context.Background()
	str := func(v any) string { raw, _ := json.Marshal(v); return string(raw) }

	first, err := p.RequestResource(ctx, mcpresources.Request{Method: mcpresources.MethodList})
	if err != nil || !strings.Contains(str(first), `"nextCursor":"page-2"`) {
		t.Fatalf("list page 1 = %s %v", str(first), err)
	}
	second, err := p.RequestResource(ctx, mcpresources.Request{Method: mcpresources.MethodList, Cursor: "page-2"})
	if err != nil || !strings.Contains(str(second), "mock://blobs/logo") || strings.Contains(str(second), "nextCursor") {
		t.Fatalf("list page 2 = %s %v", str(second), err)
	}
	tpl, err := p.RequestResource(ctx, mcpresources.Request{Method: mcpresources.MethodTemplatesList})
	if err != nil || !strings.Contains(str(tpl), `"uriTemplate":"mock://notes/{name}"`) {
		t.Fatalf("templates = %s %v", str(tpl), err)
	}
	read, err := p.RequestResource(ctx, mcpresources.Request{Method: mcpresources.MethodRead, URI: "mock://notes/readme"})
	if err != nil || !strings.Contains(str(read), "MOCK-RESOURCE-TEXT") {
		t.Fatalf("read = %s %v", str(read), err)
	}
	if _, err := p.RequestResource(ctx, mcpresources.Request{Method: mcpresources.MethodRead, URI: "mock://missing"}); err == nil ||
		err.Error() != "MCP error -32002: Resource not found" {
		t.Fatalf("missing resource err = %v", err)
	}
	s.Dispose()
	if _, err := p.RequestResource(ctx, mcpresources.Request{Method: mcpresources.MethodList}); err == nil ||
		!strings.Contains(err.Error(), "server is disconnected") {
		t.Fatalf("after dispose err = %v", err)
	}
	if s.Instructions() != "" {
		t.Fatal("instructions must clear on disposal")
	}
}

// TestResourceToolsOverRuntime drives the three shared tools through the
// mcp-resources runtime: visible only while a server is registered, blob
// payloads described to the model, unknown servers refused.
func TestResourceToolsOverRuntime(t *testing.T) {
	s := startMockSupervisor(t)
	rt := tools.NewRuntime(cordis.New())
	res := mcpresources.New(rt)
	if res.SectionText() != "" {
		t.Fatal("section must be empty without servers")
	}
	unregister, err := res.Register("echo", resourceProvider{sup: s})
	if err != nil {
		t.Fatal(err)
	}
	if _, dup := res.Register("echo", resourceProvider{sup: s}); dup == nil {
		t.Fatal("duplicate server must be rejected")
	}
	want := "## MCP resource servers\n\nUse list_mcp_resources, list_mcp_resource_templates, or read_mcp_resource with one of these names as the server argument: [\"echo\"]."
	if got := res.SectionText(); got != want {
		t.Fatalf("section = %q", got)
	}
	call := func(name string, args map[string]any) tools.ExecutionResult {
		r, err := rt.Execute(tools.ExecutionInput{CallID: "c", Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := call("read_mcp_resource", map[string]any{"server": "echo", "uri": "mock://blobs/logo"})
	text := r.Content[0].Text
	if r.IsError || !strings.HasPrefix(text, "MCP server: echo\n") ||
		!strings.Contains(text, "[binary resource: 16 base64 characters; available to programmatic callers]") || strings.Contains(text, "aGVsbG8") {
		t.Fatalf("blob render = %q", text)
	}
	if raw, _ := json.Marshal(r.Value); !strings.Contains(string(raw), "aGVsbG8gYmxvYg==") {
		t.Fatalf("canonical value must keep the blob: %s", raw)
	}
	if r := call("list_mcp_resources", map[string]any{"server": "nope"}); !r.IsError ||
		!strings.Contains(r.Error, `MCP resource server "nope" is unavailable`) {
		t.Fatalf("unknown server = %+v", r)
	}
	unregister()
	if _, ok := rt.Get("read_mcp_resource"); ok {
		t.Fatal("tools must disappear with the last server")
	}
}
