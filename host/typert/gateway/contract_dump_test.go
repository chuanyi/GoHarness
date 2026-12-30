//go:build contract_dump
// +build contract_dump

// TestDumpContract boots the full go-harness plugin tree (modulo
// production-only items that need an LLM API key or a live port) and dumps
// the registered wire surface — RPC methods, downlink frame types, cordis
// events, settings namespaces, tool names — to build/go-harness-contract.json.
// The JSON is consumed by scripts/wire-diff.mjs for the contract-level diff
// against the dsh frontend contract (build/dsh-contract.json).
//
// Build-tag isolated so it never runs under plain `go test ./...`. Run on
// demand:
//
//	go test -tags contract_dump ./host/typert/gateway/ -run TestDumpContract -v
//
// Output is overwritten every run; the file is gitignored (build/).
package typertgateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	mcpresources "go-harness/core/mcp-resources"
	"go-harness/core/settings"
	"go-harness/core/tools"
	// Importing boot pulls in boot/register.go which blank-imports every
	// plugin package; this fires all the loader.Register(name, Plugin())
	// init() calls. Without this, l.Load(contractDumpEntries(t)) would error
	// with "unknown plugin" for every entry that hasn't been registered
	// yet (only the plugins blank-imported by this test file would load).
	// boot → typertgateway is a transitive dep the boot package owns; we
	// don't reference it directly so the import is a side-effect import.
	_ "go-harness/boot"
	typertgateway "go-harness/host/typert/gateway"
	"go-harness/util/losslessjson"
)

// contractDumpOverrides adapts production entries (by id) so the tree boots
// inside a test: an OS-assigned port (no clash with a running harness), an
// in-memory search index, and llm-deepseek without a real API key. Only the
// named keys change; the rest of each entry's config is production's.
var contractDumpOverrides = map[string]map[string]any{
	"webserver":            {"host": "127.0.0.1", "port": 0},
	"session-query-sqlite": {"path": ":memory:", "openAt": "first-search"},
	"llm-deepseek":         {"apiKeyEnv": "GOHARNESS_TEST_NO_KEY"},
}

// contractDumpEntries loads the production cordis.yml so the dumped surface
// cannot drift from what `go-harness serve` mounts (the old hand-maintained
// table silently missed terminal-controller and friends). mcp-client entries
// are disabled because they reach outside the process without adding wire
// contract (they spawn external commands; their tools are the server's, not
// go-harness's).
func contractDumpEntries(t *testing.T) []loader.Entry {
	t.Helper()
	path := filepath.Join(goHarnessRoot(t), "cordis.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	entries, err := loader.ParseEntries(data)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return adaptContractEntries(entries)
}

func adaptContractEntries(entries []loader.Entry) []loader.Entry {
	out := make([]loader.Entry, 0, len(entries))
	for _, e := range entries {
		if e.Name == "mcp-client" {
			e.Disabled = true
		}
		// dsh's contract lists plugin_manager although presets mount it
		// disabled; dump the tool so the comparison sees it.
		if e.ID == "tool-plugin-manager" {
			e.Disabled = false
		}
		if patch, ok := contractDumpOverrides[e.ID]; ok {
			cfg := make(map[string]any, len(e.Config)+len(patch))
			for k, v := range e.Config {
				cfg[k] = v
			}
			for k, v := range patch {
				cfg[k] = v
			}
			e.Config = cfg
		}
		if len(e.Entries) > 0 {
			e.Entries = adaptContractEntries(e.Entries)
		}
		out = append(out, e)
	}
	return out
}

// noResources is a resource provider that serves nothing.
type noResources struct{}

func (noResources) RequestResource(context.Context, mcpresources.Request) (losslessjson.Value, error) {
	return nil, fmt.Errorf("contract dump serves no resources")
}

func TestDumpContract(t *testing.T) {
	t.Setenv("GOHARNESS_HOME", t.TempDir())

	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.Load(contractDumpEntries(t)); err != nil {
		t.Fatalf("contract dump boot: %v", err)
	}
	defer ctx.Dispose()
	// Same post-load services cmd/go-harness/main.go provides; plugin-inventory
	// (pluginInventory/*, dynamicCordisRunner/*) waits on pluginLoader.
	if _, err := ctx.Provide("pluginCatalog", l.Entries(), nil); err != nil {
		t.Fatalf("provide pluginCatalog: %v", err)
	}
	if _, err := ctx.Provide("pluginLoader", l, nil); err != nil {
		t.Fatalf("provide pluginLoader: %v", err)
	}
	// mcp-client servers are disabled above; dsh's contract lists the three
	// shared resource tools statically, so materialize them with a no-op
	// provider (mcp-resources exposes them only while a server is registered).
	if res, ok := cordis.GetAs[*mcpresources.Runtime](ctx, mcpresources.ServiceName); ok {
		if _, err := res.Register("contract-dump", noResources{}); err != nil {
			t.Fatalf("register contract-dump resources: %v", err)
		}
	}

	// RPC methods + downlink frame types from the gateway.
	g, ok := cordis.GetAs[*typertgateway.Gateway](ctx, "typertGateway")
	if !ok {
		t.Fatal("typertGateway service missing — controller wiring regressed")
	}
	specs := g.MethodSpecs()
	rpcMethods := rpcMethodsFromGateway(g.Methods(), specs)
	// Stream-mode endpoints (dsh @Remote({ mode: 'stream' })) are
	// registered via RegisterStream and live in a separate map. The
	// wire-diff schema treats them as plain RPC methods for parity
	// checking (the dsh side emits them with the same @Remote
	// descriptor in the remotes client), so we merge them in.
	for _, m := range g.StreamMethods() {
		ns, method := splitSlash(m)
		entry := map[string]any{
			"id":        m,
			"namespace": ns,
			"method":    method,
		}
		// Phase B.2 boundary fix: stream handlers registered via
		// RegisterTypedStream[T] also land in g.methodSpecs; pull the
		// field list from there so the contract diff sees the same
		// shape parity it sees for unary RegisterTyped[T] handlers.
		if params, ok := specs[m]; ok && len(params) > 0 {
			entry["parameters"] = params
		} else {
			entry["parameters"] = []string{}
		}
		rpcMethods = append(rpcMethods, entry)
	}
	frames := g.FrameEventNames()
	frameEntries := make([]map[string]any, 0, len(frames))
	for _, name := range frames {
		frameEntries = append(frameEntries, map[string]any{
			"name": name,
			"kind": "downlink-frame",
		})
	}

	// Cordis typed events from the package registry. These are also pushed
	// to the frontend over /api/remote.mux but ride on a separate channel
	// from the Frame* constants.
	cordisEventEntries := make([]map[string]any, 0, 32)
	for _, name := range cordis.EnumerateEvents() {
		cordisEventEntries = append(cordisEventEntries, map[string]any{
			"name": name,
			"kind": "cordis",
		})
	}

	// Settings namespaces from the registered Service.
	svc, ok := cordis.GetAs[*settings.Service](ctx, "settings")
	if !ok {
		t.Fatal("settings service missing")
	}
	descs := svc.Describe(true)
	settingsNS := make([]map[string]any, 0, len(descs))
	for _, d := range descs {
		settingsNS = append(settingsNS, map[string]any{"ns": d.NS})
	}

	// Tools from the runtime registry.
	rt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		t.Fatal("tools runtime missing")
	}
	toolList := make([]map[string]any, 0, 32)
	for _, s := range rt.List() {
		toolList = append(toolList, map[string]any{"name": s.Name})
	}

	out := map[string]any{
		"version":            "1",
		"source":             "go-harness-boot",
		"rpcMethods":         rpcMethods,
		"events":             append(frameEntries, cordisEventEntries...),
		"settingsNamespaces": settingsNS,
		"tools":              toolList,
	}

	path := contractDumpOutputPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir build/: %v", err)
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	t.Logf("wrote %s — %d RPC, %d events, %d settings, %d tools",
		path,
		len(rpcMethods),
		len(frameEntries)+len(cordisEventEntries),
		len(settingsNS),
		len(toolList),
	)
}

// rpcMethodsFromGateway converts the slash-form method list returned by
// Gateway.Methods() into the JSON entry shape wire-diff.mjs expects:
// {id, namespace, method, parameters} per row. The parameters list is
// looked up from the Gateway.MethodSpecs() map populated by
// RegisterTyped[T] via reflection — methods registered via plain
// Register() (no T parameter introspection) report parameters:[].
func rpcMethodsFromGateway(methods []string, specs map[string][]string) []map[string]any {
	out := make([]map[string]any, 0, len(methods))
	for _, m := range methods {
		ns, method := splitSlash(m)
		entry := map[string]any{
			"id":        m,
			"namespace": ns,
			"method":    method,
			// Always emit a key (even if empty) so wire-diff.mjs sees
			// an honest "Go has zero params" rather than a missing
			// field it might interpret as "shape unknown".
			"parameters": specs[m],
		}
		if entry["parameters"] == nil {
			entry["parameters"] = []string{}
		}
		out = append(out, entry)
	}
	return out
}

func splitSlash(s string) (string, string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

// contractDumpOutputPath computes the absolute path to the JSON output file
// using the location of this test file (not the working directory — `go test
// ./...` may change cwd). The test file lives at
// <go-harness>/host/typert/gateway/contract_dump_test.go, so two levels up
// lands on the go-harness root.
func contractDumpOutputPath(t *testing.T) string {
	return filepath.Join(goHarnessRoot(t), "build", "go-harness-contract.json")
}

// goHarnessRoot is the go-harness module root, located from this file.
func goHarnessRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	dir := filepath.Dir(file)                            // .../host/typert/gateway/
	return filepath.Dir(filepath.Dir(filepath.Dir(dir))) // .../go-harness/
}
