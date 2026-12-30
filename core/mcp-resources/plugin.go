// Package mcpresources is the Go port of @deepseek-ai/dsh-mcp-resources:
// the three shared model-facing resource tools (list_mcp_resources,
// list_mcp_resource_templates, read_mcp_resource) over the resource access
// each configured MCP server registers. The tools exist while at least one
// server is registered; each call names its server explicitly and reads
// content only when called. Resource text enters the conversation; binary
// payloads are described to the model and kept for programmatic callers.
//
// Go adaptation: dsh scopes providers per agent scope; go-harness mounts
// MCP servers on the host composition only, so there is one global scope.
package mcpresources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	systemprompt "go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// ServiceName is the ctx service key (dsh ctx.mcpResources).
const ServiceName = "mcpResources"

// Resource methods (dsh McpResourceRequest).
const (
	MethodList          = "resources/list"
	MethodTemplatesList = "resources/templates/list"
	MethodRead          = "resources/read"
)

// Request is one resource operation, with server-owned cursors and URIs.
type Request struct {
	Method string
	Cursor string // list methods; "" = first page
	URI    string // resources/read
}

// Provider is one configured server's resource access, owned by its MCP
// connection (dsh McpResourceProvider).
type Provider interface {
	RequestResource(ctx context.Context, req Request) (losslessjson.Value, error)
}

// Runtime is the ctx service "mcpResources".
type Runtime struct {
	rt *tools.ToolRuntime

	mu           sync.Mutex
	servers      map[string]Provider
	disposeTools func()
}

// New builds the runtime over a tool registry.
func New(rt *tools.ToolRuntime) *Runtime {
	return &Runtime{rt: rt, servers: map[string]Provider{}}
}

// Register adds one server and exposes the resource tools while any
// server is registered; the returned disposer removes this registration.
func (r *Runtime) Register(server string, p Provider) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.servers[server]; dup {
		return nil, fmt.Errorf("MCP resource server %q is already registered in this scope", server)
	}
	if len(r.servers) == 0 {
		dispose, err := r.registerTools()
		if err != nil {
			return nil, err
		}
		r.disposeTools = dispose
	}
	r.servers[server] = p
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.servers[server] != p {
				return
			}
			delete(r.servers, server)
			if len(r.servers) == 0 && r.disposeTools != nil {
				r.disposeTools()
				r.disposeTools = nil
			}
		})
	}, nil
}

// Servers returns the registered server names, sorted.
func (r *Runtime) Servers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.servers))
	for n := range r.servers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// request resolves the named server before any network operation.
func (r *Runtime) request(ctx context.Context, server string, req Request) (losslessjson.Value, error) {
	r.mu.Lock()
	p := r.servers[server]
	r.mu.Unlock()
	if p == nil {
		return nil, fmt.Errorf("MCP resource server %q is unavailable in this agent's scope", server)
	}
	return p.RequestResource(ctx, req)
}

// SectionText is the prompt section naming the resource servers (dsh
// mcp-resource-servers); empty while none is registered.
func (r *Runtime) SectionText() string {
	names := r.Servers()
	if len(names) == 0 {
		return ""
	}
	raw, _ := json.Marshal(names)
	return "## MCP resource servers\n\n" +
		"Use list_mcp_resources, list_mcp_resource_templates, or read_mcp_resource with one of these names " +
		"as the server argument: " + string(raw) + "."
}

var (
	listParams = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
		`"server":{"type":"string","description":"Configured MCP server name."},` +
		`"cursor":{"type":"string","description":"Continuation cursor returned by this server."}},` +
		`"required":["server"]}`))
	readParams = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
		`"server":{"type":"string","description":"Configured MCP server name."},` +
		`"uri":{"type":"string","description":"Resource URI to read."}},` +
		`"required":["server","uri"]}`))
)

func argString(args losslessjson.Value, key string) string {
	m, _ := args.(map[string]any)
	s, _ := m[key].(string)
	return s
}

// registerTools registers the three shared tools; the disposer removes
// them all.
func (r *Runtime) registerTools() (func(), error) {
	list := func(method string) func(context.Context, losslessjson.Value, tools.RunContext) (losslessjson.Value, error) {
		return func(ctx context.Context, args losslessjson.Value, _ tools.RunContext) (losslessjson.Value, error) {
			return r.request(ctx, argString(args, "server"), Request{Method: method, Cursor: argString(args, "cursor")})
		}
	}
	defs := []*tools.ToolDefinition{
		{
			Name:        "list_mcp_resources",
			Description: "List resources available from an MCP server.",
			Parameters:  listParams,
			Execute:     list(MethodList),
			Render:      Render,
		},
		{
			Name:        "list_mcp_resource_templates",
			Description: "List parameterized resource URI templates from an MCP server.",
			Parameters:  listParams,
			Execute:     list(MethodTemplatesList),
			Render:      Render,
		},
		{
			Name:        "read_mcp_resource",
			Description: "Read an MCP resource by URI from the named server. Use a listed URI or an expanded resource template.",
			Parameters:  readParams,
			Execute: func(ctx context.Context, args losslessjson.Value, _ tools.RunContext) (losslessjson.Value, error) {
				return r.request(ctx, argString(args, "server"), Request{Method: MethodRead, URI: argString(args, "uri")})
			},
			Render: Render,
		},
	}
	var disposers []func()
	for _, d := range defs {
		dispose, err := r.rt.Register(d)
		if err != nil {
			for _, x := range disposers {
				x()
			}
			return nil, err
		}
		disposers = append(disposers, dispose)
	}
	return func() {
		for _, x := range disposers {
			x()
		}
	}, nil
}

// Render is the model-facing text: the server attribution and the result
// JSON with every string `blob` replaced by a description (dsh
// renderResourceResult).
func Render(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
	rendered, err := json.Marshal(describeBlobs(value))
	if err != nil {
		return nil, err
	}
	return []llm.ContentBlock{llm.NewTextBlock("MCP server: " + argString(args, "server") + "\n" + string(rendered))}, nil
}

func describeBlobs(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if s, ok := item.(string); ok && k == "blob" {
				out[k] = fmt.Sprintf("[binary resource: %d base64 characters; available to programmatic callers]", len(s))
				continue
			}
			out[k] = describeBlobs(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = describeBlobs(item)
		}
		return out
	}
	return v
}

// Plugin mounts the runtime and its prompt section.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "mcp-resources",
		Inject: []string{"tools"},
		Apply: func(ctx *cordis.Context, _ any) error {
			rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			if !ok {
				return errors.New("mcp-resources: tools service missing")
			}
			runtime := New(rt)
			if _, err := ctx.Provide(ServiceName, runtime, nil); err != nil {
				return err
			}
			if sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt"); ok {
				dispose, err := sp.Section("mcp-resource-servers", func(string) string { return runtime.SectionText() })
				if err != nil {
					return err
				}
				return ctx.Effect(func() (func() error, error) {
					return func() error {
						dispose()
						return nil
					}, nil
				})
			}
			return nil
		},
	}
}

func init() { loader.Register("mcp-resources", Plugin()) }
