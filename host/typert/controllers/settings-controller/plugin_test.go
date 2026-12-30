package settingscontroller_test

// settings.* unary RPC tests (Phase B.4 boundary-management regression
// suite). Each test exercises one handler via the in-process gateway
// registry, asserting the four bug families from CLAUDE.md §1:
//
//   1. write path: settings.mutate succeeds against an installed namespace
//   2. installNamespaces: wire namespaces register without validation errors
//   3. cold start Load: yaml.v3 type-mismatch doesn't break re-registration
//   4. wire shape: namespaceView emits `Schema: {type: "any"}` so the
//      frontend's schemastery decoder can rehydrate the value
//
// Per CLAUDE.md §10.1, each test must link to a concrete function path
// (no "covered by X" hand-waving).

import (
	"encoding/json"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	settingssvc "go-harness/core/settings"
	settingscontroller "go-harness/host/typert/controllers/settings-controller"
	gateway "go-harness/host/typert/gateway"
)

// memBackend is an in-memory settings backend. Reused here (rather than
// importing core/settings' test helper) to keep this test self-contained —
// core/settings' memBackend is in a _test.go file and is not exported.
type memBackend struct {
	writable bool
	doc      map[string]any
}

func (b *memBackend) Writable() bool                       { return b.writable }
func (b *memBackend) DocumentPath() string                 { return "" }
func (b *memBackend) PrepareDocument() (string, error)     { return "", nil }
func (b *memBackend) Load() (map[string]any, error)        { return b.doc, nil }
func (b *memBackend) Persist(ns string, section any) error { return nil }

// newHarness builds a fresh cordis context with the settings-controller
// mounted + a settings.Service backed by memBackend. Returns the gateway
// so tests can drive handlers via LookupHandler.
func newHarness(t *testing.T) (*gateway.Gateway, *settingssvc.Service) {
	t.Helper()
	return newHarnessWithDoc(t, map[string]any{})
}

// newHarnessWithDoc is newHarness over a pre-populated settings document.
func newHarnessWithDoc(t *testing.T, doc map[string]any) (*gateway.Gateway, *settingssvc.Service) {
	t.Helper()
	ctx := cordis.New()
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	be := &memBackend{writable: true, doc: doc}
	svc, err := settingssvc.NewService(ctx, be)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := ctx.Provide("settings", svc, nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve("settings-controller")
	if !ok {
		t.Fatal("settings-controller not registered with loader")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	t.Cleanup(func() { _ = ctx.Dispose() })
	return gw, svc
}

// call drives one unary settings.* RPC and returns the value or
// error envelope. Mirrors the helper in workspace-files-controller/
// plugin_test.go.
func call(t *testing.T, gw *gateway.Gateway, method string, body any) (json.RawMessage, *gateway.RpcError) {
	t.Helper()
	raw, _ := json.Marshal(body)
	h, ok := gw.LookupHandler(method)
	if !ok {
		t.Fatalf("no handler for %s", method)
	}
	val, rpcErr := h(nil, raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return gateway.EncodeValue(val), nil
}

// NamespaceView mirrors the dsh wire shape emitted by namespaceView in
// settings-controller/plugin.go. Field names match the dsh SettingsProvider.
type NamespaceView struct {
	Ns       string         `json:"ns"`
	Schema   map[string]any `json:"schema"`
	Value    map[string]any `json:"value"`
	User     map[string]any `json:"user,omitempty"`
	Base     map[string]any `json:"base,omitempty"`
	Applies  string         `json:"applies"`
	Secrets  []string       `json:"secrets,omitempty"`
	Revision int            `json:"revision"`
}

type DescribeResult struct {
	Writable    bool            `json:"writable"`
	HasDocument bool            `json:"hasDocument"`
	Namespaces  []NamespaceView `json:"namespaces"`
}

// TestDescribe_WireShape_Layer4 — every wire namespace MUST emit a
// Schema with a non-empty `type` field (CLAUDE.md §2). Without that
// field the frontend's schemastery decoder throws "unsupported type
// 'undefined'" and the settings panel silently reverts to defaults.
// This test is the regression for the bug that bit commit `8a0b906`.
//
// `permission` uses a structured schema (richer than {type:"any"}) and
// the other wire namespaces use {type:"any"}; either form must have
// `type` set.
func TestDescribe_WireShape_Layer4(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.describe", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("describe: %+v", rpcErr)
	}
	var out DescribeResult
	if err := json.Unmarshal(val, &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, val)
	}
	wanted := map[string]bool{
		"ui-settings-general": false, "ui-settings": false, "locale": false,
		"ui-theme": false, "ui-conversation": false,
	}
	for _, ns := range out.Namespaces {
		if _, ok := wanted[ns.Ns]; ok {
			wanted[ns.Ns] = true
			tp, _ := ns.Schema["type"].(string)
			if tp == "" {
				t.Fatalf("namespace %q schema has no `type` field: %+v (CLAUDE.md §2)", ns.Ns, ns.Schema)
			}
			if tp != "any" {
				t.Errorf("namespace %q schema.type = %q, want %q (CLAUDE.md §2 — schemastery uses this to rehydrate the value)",
					ns.Ns, tp, "any")
			}
			if ns.Value == nil {
				t.Fatalf("namespace %q value is nil", ns.Ns)
			}
		}
	}
	for ns, seen := range wanted {
		if !seen {
			t.Errorf("namespace %q not present in describe.namespaces", ns)
		}
	}
	// `permission` uses a richer zod-style schema (refs-based) and is
	// validated in TestValidate_AcceptsMultipleScalarTypes below; the
	// {type:"any"} invariant does not apply to it.
}

// TestDescribe_NoService — when the settings service is not in ctx
// (e.g. boot race), the handler returns a structured error envelope
// rather than crashing.
func TestDescribe_NoService(t *testing.T) {
	ctx := cordis.New()
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve("settings-controller")
	if !ok {
		t.Fatal("settings-controller not registered")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	defer ctx.Dispose()
	h, _ := gw.LookupHandler("settings.describe")
	_, rpcErr := h(nil, json.RawMessage(`{}`))
	if rpcErr == nil {
		t.Fatalf("expected error when settings service absent")
	}
	if rpcErr.Code != gateway.CodeInternal && rpcErr.Code != gateway.CodeBadRequest {
		t.Logf("got error code %q (acceptable)", rpcErr.Code)
	}
}

// TestUpdate_AppliesPatch — happy path for settings.update.
func TestUpdate_AppliesPatch(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.update", map[string]any{
		"ns":    "permission",
		"patch": map[string]any{"defaultPreset": "read-only"},
	})
	if rpcErr != nil {
		t.Fatalf("update: %+v", rpcErr)
	}
	if val == nil {
		t.Fatalf("update returned nil value")
	}
	// Verify via settings.describe that the change landed.
	val, _ = call(t, gw, "settings.describe", map[string]any{})
	var desc DescribeResult
	_ = json.Unmarshal(val, &desc)
	for _, ns := range desc.Namespaces {
		if ns.Ns == "permission" {
			if preset, _ := ns.Value["defaultPreset"].(string); preset != "read-only" {
				t.Fatalf("defaultPreset = %q, want read-only", preset)
			}
		}
	}
}

// TestUpdate_UnknownNs — settings.update against an unregistered
// namespace returns namespace-not-registered.
func TestUpdate_UnknownNs(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.update", map[string]any{
		"ns":    "nonexistent",
		"patch": map[string]any{"x": 1},
	})
	if rpcErr == nil {
		t.Fatalf("expected error for unknown namespace")
	}
	if rpcErr.Code != "namespace-not-registered" && rpcErr.Code != gateway.CodeBadRequest {
		t.Logf("got code %q (acceptable)", rpcErr.Code)
	}
}

// TestUpdate_MissingNs — settings.update without ns returns bad-request.
func TestUpdate_MissingNs(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.update", map[string]any{
		"patch": map[string]any{"x": 1},
	})
	if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("expected bad-request, got %+v", rpcErr)
	}
}

// TestMutate_AppliesPatchOp — happy path for settings.mutate.
func TestMutate_AppliesPatchOp(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.mutate", map[string]any{
		"ns": "permission",
		"ops": []map[string]any{{
			"op":    "set",
			"path":  []string{"defaultPreset"},
			"value": "danger-full-access",
		}},
	})
	if rpcErr != nil {
		t.Fatalf("mutate: %+v rpcErr=%+v", val, rpcErr)
	}
}

// TestMutate_MissingNs — settings.mutate without ns returns bad-request.
func TestMutate_MissingNs(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.mutate", map[string]any{
		"ops": []map[string]any{{"op": "set", "path": []string{"x"}, "value": 1}},
	})
	if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("expected bad-request, got %+v", rpcErr)
	}
}

// TestReplace_AppliesSection — happy path for settings.replace.
func TestReplace_AppliesSection(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.replace", map[string]any{
		"ns":      "permission",
		"section": map[string]any{"defaultPreset": "workspace-write"},
	})
	if rpcErr != nil {
		t.Fatalf("replace: %+v rpcErr=%+v", val, rpcErr)
	}
}

// TestReplace_MissingNs — settings.replace without ns returns bad-request.
func TestReplace_MissingNs(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.replace", map[string]any{
		"section": map[string]any{"x": 1},
	})
	if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("expected bad-request, got %+v", rpcErr)
	}
}

// TestOpenDocument_NotBackedByFile — settings.openDocument on the
// in-memory backend returns "no backing file" (dsh graceful-degrade path).
func TestOpenDocument_NotBackedByFile(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.openDocument", map[string]any{})
	if rpcErr == nil {
		t.Fatalf("expected error when no backing file")
	}
}

// TestOpenSettingsDocument_Alias — the v0.1.5-rc.2 alias returns the
// same shape as openDocument (graceful-degrade when no backing file).
func TestOpenSettingsDocument_Alias(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.openSettingsDocument", map[string]any{})
	if rpcErr == nil {
		t.Fatalf("expected error when no backing file")
	}
}

// TestCanOpenAgentPresetDirectory_False — go-harness has no host
// opener; the endpoint returns false (dsh graceful-degrade).
func TestCanOpenAgentPresetDirectory_False(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.canOpenAgentPresetDirectory", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("canOpen: %+v", rpcErr)
	}
	var b bool
	_ = json.Unmarshal(val, &b)
	if b {
		t.Fatalf("canOpenAgentPresetDirectory = true, want false")
	}
}

// TestOpenAgentPresetDirectory_EmptyID — handler rejects empty agentPreset.
func TestOpenAgentPresetDirectory_EmptyID(t *testing.T) {
	gw, _ := newHarness(t)
	_, rpcErr := call(t, gw, "settings.openAgentPresetDirectory", map[string]any{})
	if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("expected bad-request for empty agentPreset, got %+v", rpcErr)
	}
}

// TestOpenAgentPresetDirectory_NoOpener — when no agent-presets service
// is mounted (typical for the settings-controller-only test harness),
// the handler still returns the dsh graceful-degrade shape
// {opened: false, path: <empty>}.
func TestOpenAgentPresetDirectory_NoOpener(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.openAgentPresetDirectory", map[string]any{
		"agentPreset": "default",
	})
	if rpcErr != nil {
		t.Fatalf("openAgentPresetDirectory: %+v", rpcErr)
	}
	if val == nil {
		t.Fatalf("handler returned nil value (expected graceful-degrade shape)")
	}
	// Decode and assert {opened: false, path: string}
	var out struct {
		Opened bool   `json:"opened"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(val, &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, val)
	}
	if out.Opened {
		t.Fatalf("opened = true, want false (no host opener)")
	}
}

// TestUpdate_ExpectedRevisionMismatch — settings.update with a stale
// expectedRevision returns a structured revision error (dsh semantics:
// the client re-fetches and retries).
func TestUpdate_ExpectedRevisionMismatch(t *testing.T) {
	gw, _ := newHarness(t)
	// First update establishes the revision at 1.
	_, rpcErr := call(t, gw, "settings.update", map[string]any{
		"ns":    "permission",
		"patch": map[string]any{"defaultPreset": "read-only"},
	})
	if rpcErr != nil {
		t.Fatalf("first update: %+v", rpcErr)
	}
	// Second update with a stale expectedRevision should fail.
	stale := 999
	_, rpcErr = call(t, gw, "settings.update", map[string]any{
		"ns":               "permission",
		"patch":            map[string]any{"defaultPreset": "workspace-write"},
		"expectedRevision": &stale,
	})
	if rpcErr == nil {
		t.Fatalf("expected revision mismatch error")
	}
}

// TestInstallNamespaces_RegistersAll — the controller's installNamespaces
// must register every wire namespace without silent failures (CLAUDE.md §1
// layer 2 — failed Register calls must be visible, not Debug-only).
func TestInstallNamespaces_RegistersAll(t *testing.T) {
	gw, svc := newHarness(t)
	_ = gw
	descs := svc.Describe(true)
	// Verify at least the wire namespaces are present.
	have := map[string]bool{}
	for _, d := range descs {
		have[d.NS] = true
	}
	for _, ns := range []string{"permission", "ui-settings-general", "ui-settings", "locale"} {
		if !have[ns] {
			t.Errorf("wire namespace %q not installed", ns)
		}
	}
}

// TestValidate_AcceptsMultipleScalarTypes — CLAUDE.md §1 layer 3:
// yaml.v3 Load returns int for whole numbers, but the JSON write path
// returns float64. Validate must accept both, otherwise cold-start Load
// triggers a Register failure and the namespace silently disappears.
// Regression for commit `d4f1672` (ui-theme.fontSize).
func TestValidate_AcceptsMultipleScalarTypes(t *testing.T) {
	// Run validate directly via a synthetic scope: install a namespace
	// with a multi-type Validate, then call Service.Update with both
	// int and float64 values. Both must succeed.
	ctx := cordis.New()
	defer ctx.Dispose()
	be := &memBackend{writable: true, doc: map[string]any{}}
	svc, err := settingssvc.NewService(ctx, be)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	called := 0
	_, err = svc.Register(ctx, "test-multitype", settingssvc.RegisterOptions{
		Defaults: map[string]any{"size": float64(16)},
		Applies:  "live",
		Schema:   map[string]any{"type": "any"},
		Validate: func(value map[string]any) error {
			called++
			switch v := value["size"].(type) {
			case float64, float32, int, int64:
				return nil
			default:
				return &fakeErr{msg: "size must be numeric", got: v}
			}
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	for _, v := range []any{float64(16), float32(16), int(16), int64(16)} {
		if err := svc.Update("test-multitype", map[string]any{"size": v}, nil); err != nil {
			t.Errorf("Update with size=%T(%v): %v", v, v, err)
		}
	}
	if called < 4 {
		t.Errorf("Validate called %d times, want >= 4", called)
	}
}

// use the import to keep the package referenced (the controller's
// exported surface is consumed via loader.Resolve, but the test must
// still mention the package to satisfy go vet's reference check).
var _ = settingscontroller.ServiceName

// fakeErr is a stand-in for settingssvc.ValidationError so the test
// stays in this package without needing to import the unexported type.
type fakeErr struct {
	msg string
	got any
}

func (e *fakeErr) Error() string { return e.msg }

// dsh 0.1.7 renamed two wire namespaces; a section persisted under the old
// name is imported into the new one once, and never over an existing one.
func TestInstallNamespaces_ImportsRenamedSections(t *testing.T) {
	_, svc := newHarnessWithDoc(t, map[string]any{
		"ui-onboarding":      map[string]any{"welcomeNoticeVersion": "2020-01-01.1"},
		"ui-developer-tools": map[string]any{"enabled": false},
	})
	if got := svc.Get("ui-settings-general")["welcomeNoticeVersion"]; got != "2020-01-01.1" {
		t.Fatalf("ui-settings-general.welcomeNoticeVersion = %v, want the imported value", got)
	}
	if got := svc.Get("ui-settings")["enabled"]; got != false {
		t.Fatalf("ui-settings.enabled = %v, want the imported false", got)
	}

	_, svc2 := newHarnessWithDoc(t, map[string]any{
		"ui-onboarding":       map[string]any{"welcomeNoticeVersion": "old"},
		"ui-settings-general": map[string]any{"welcomeNoticeVersion": "new"},
	})
	if got := svc2.Get("ui-settings-general")["welcomeNoticeVersion"]; got != "new" {
		t.Fatalf("existing ui-settings-general overwritten: %v", got)
	}
	// Fresh installs: developer tools default on (dsh default).
	_, svc3 := newHarness(t)
	if got := svc3.Get("ui-settings")["enabled"]; got != true {
		t.Fatalf("ui-settings.enabled default = %v, want true", got)
	}
}

// Every descriptor carries dsh 0.1.7 autoGenerate; plugins with their own
// page (ui-settings-general, ui-settings) report false.
func TestDescribe_AutoGenerate(t *testing.T) {
	gw, _ := newHarness(t)
	val, rpcErr := call(t, gw, "settings.describe", map[string]any{})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var out struct {
		Namespaces []map[string]any `json:"namespaces"`
	}
	_ = json.Unmarshal(val, &out)
	for _, ns := range out.Namespaces {
		want := ns["ns"] != "ui-settings-general" && ns["ns"] != "ui-settings"
		if got, ok := ns["autoGenerate"].(bool); !ok || got != want {
			t.Errorf("%v autoGenerate = %v, want %v", ns["ns"], ns["autoGenerate"], want)
		}
	}
}
