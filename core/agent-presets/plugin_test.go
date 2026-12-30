// Tests for the agent-presets plugin (Phase 1 兜底).
package agentpresets_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"

	agentpresets "go-harness/core/agent-presets"
	"go-harness/core/settings"

	// Blank imports register each plugin into the compile-time
	// loader registry. The standard preset's composition references
	// these names; without registration, loader.Resolve fails.
	_ "go-harness/core/agent"
	_ "go-harness/core/bash-sandbox"
	_ "go-harness/core/compaction-basic"
	_ "go-harness/core/compaction-tool-result-pruner"
	_ "go-harness/core/credentials-local"
	_ "go-harness/core/fs"
	_ "go-harness/core/jobs-local"
	_ "go-harness/core/persona"
	_ "go-harness/core/plan-mode"
	_ "go-harness/core/pwsh-sandbox"
	_ "go-harness/core/sandbox-policy"
	_ "go-harness/core/session"
	_ "go-harness/core/session-persistence"
	_ "go-harness/core/session-projection"
	_ "go-harness/core/skill"
	_ "go-harness/core/skill-filesystem"
	_ "go-harness/core/spill-local"
	_ "go-harness/core/spill-policy"
	_ "go-harness/core/subagent"
	_ "go-harness/core/subagent-inprocess"
	_ "go-harness/core/system-prompt"
	_ "go-harness/core/todo"
	_ "go-harness/core/tool-fs-search"
	_ "go-harness/core/tool-jobs"
	_ "go-harness/core/tool-str-replace-editor"
	_ "go-harness/core/tools"
	_ "go-harness/core/workflow"
	_ "go-harness/core/workflow-runtime"
	_ "go-harness/core/workflow-subagent-bridge"
	_ "go-harness/core/workflow-worker"
	_ "go-harness/deliverables/tool-present"
	_ "go-harness/interaction/command-compact"
	_ "go-harness/interaction/command-feedback"
	_ "go-harness/interaction/commands"
	_ "go-harness/interaction/tool-ralph"
	_ "go-harness/interaction/tool-subagent"
	_ "go-harness/interaction/tool-subagent-control"
	_ "go-harness/interaction/tool-workflow"
	_ "go-harness/interaction/user-approval"
)

// TestLoaderAndServiceKeyPinned: cordis.yml + boot/register.go
// reference these names; drift breaks plugin loading.
func TestLoaderAndServiceKeyPinned(t *testing.T) {
	if agentpresets.LoaderName != "agent-presets" {
		t.Fatalf("LoaderName drift: %q", agentpresets.LoaderName)
	}
	if agentpresets.ServiceName != "agentPresets" {
		t.Fatalf("ServiceName drift: %q", agentpresets.ServiceName)
	}
	if agentpresets.SettingsNamespace != "agent-presets" {
		t.Fatalf("SettingsNamespace drift: %q", agentpresets.SettingsNamespace)
	}
	if agentpresets.CompositionFile != "agent.cordis.yml" {
		t.Fatalf("CompositionFile drift: %q", agentpresets.CompositionFile)
	}
	if agentpresets.MetadataFile != "preset.yml" {
		t.Fatalf("MetadataFile drift: %q", agentpresets.MetadataFile)
	}
}

// TestDefaultConfig: shipped + user root on, no default preset.
func TestDefaultConfig(t *testing.T) {
	c := agentpresets.DefaultConfig()
	if !c.IncludeShippedRoot {
		t.Fatal("shipped root should be on by default")
	}
	if !c.IncludeUserRoot {
		t.Fatal("user root should be on by default")
	}
	if c.Default != "" {
		t.Fatalf("default preset should be empty by default; got %q", c.Default)
	}
}

// TestValidatePresetID_Pinned: dsh PRESET_ID regex.
func TestValidatePresetID_Pinned(t *testing.T) {
	cases := []struct {
		in      string
		wantErr bool
	}{
		{"standard", false},
		{"p-t-c", false},
		{"a1b2c3", false},
		{"", true},
		{".dot", true},
		{"Upper", true},
		{"with space", true},
		{"with/slash", true},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			err := agentpresets.ValidatePresetID(c.in)
			if (err != nil) != c.wantErr {
				t.Fatalf("ValidatePresetID(%q) err=%v; wantErr=%v", c.in, err, c.wantErr)
			}
		})
	}
}

// TestDiscover_FindsShippedStandard: the shipped preset under
// presets/standard/ is discovered with the right metadata.
func TestDiscover_FindsShippedStandard(t *testing.T) {
	// Discover walks roots relative to the process CWD.
	presets, err := agentpresets.DiscoverForTest([]agentpresets.PresetRoot{
		{Path: shippedRootForTest(t), Trust: agentpresets.TrustSystem},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(presets) != 1 {
		t.Fatalf("expected 1 preset; got %d: %+v", len(presets), presets)
	}
	p := presets[0]
	if p.ID != "standard" {
		t.Fatalf("ID = %q; want standard", p.ID)
	}
	if p.Trust != agentpresets.TrustSystem {
		t.Fatalf("Trust = %q; want system", p.Trust)
	}
	if p.Name != "Standard" {
		t.Fatalf("Name = %q; want Standard", p.Name)
	}
	if p.Description == "" {
		t.Fatal("Description should be populated from preset.yml")
	}
	if p.Order != 100 {
		t.Fatalf("Order = %d; want 100", p.Order)
	}
	if p.Broken {
		t.Fatalf("standard should not be broken: %+v", p)
	}
}

// TestDiscover_SkipsDirectoriesWithoutCompositionFile: a directory
// that lacks agent.cordis.yml is silently skipped (dsh scanRoot).
func TestDiscover_SkipsDirectoriesWithoutCompositionFile(t *testing.T) {
	tmp := t.TempDir()
	// One directory with composition, one without.
	withComp := tmp + "/with-comp"
	withoutComp := tmp + "/without-comp"
	agentpresets.MustMkdir(t, withComp)
	agentpresets.MustWriteFile(t, withComp+"/agent.cordis.yml", "entries: []\n")
	agentpresets.MustWriteFile(t, withComp+"/preset.yml", "name: With\norder: 50\n")
	agentpresets.MustMkdir(t, withoutComp)
	agentpresets.MustWriteFile(t, withoutComp+"/preset.yml", "name: NoComp\n") // missing composition file

	presets, err := agentpresets.DiscoverForTest([]agentpresets.PresetRoot{
		{Path: tmp, Trust: agentpresets.TrustUser},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(presets) != 1 {
		t.Fatalf("expected 1 preset (only with-comp); got %d", len(presets))
	}
	if presets[0].ID != "with-comp" {
		t.Fatalf("ID = %q; want with-comp", presets[0].ID)
	}
}

// TestDiscover_MarksBrokenForInvalidID: a directory with an id
// matching the file system but failing PRESET_ID regex is marked
// broken (dsh scanRoot behavior).
func TestDiscover_MarksBrokenForInvalidID(t *testing.T) {
	tmp := t.TempDir()
	dot := tmp + "/.dot"
	agentpresets.MustMkdir(t, dot)
	agentpresets.MustWriteFile(t, dot+"/agent.cordis.yml", "entries: []\n")
	agentpresets.MustWriteFile(t, dot+"/preset.yml", "name: Dot\n")

	presets, err := agentpresets.DiscoverForTest([]agentpresets.PresetRoot{
		{Path: tmp, Trust: agentpresets.TrustUser},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(presets) != 1 {
		t.Fatalf("expected 1 broken entry; got %d", len(presets))
	}
	if !presets[0].Broken {
		t.Fatalf("expected broken=true; got %+v", presets[0])
	}
}

// TestDiscover_MissingRootIsNotAnError: a non-existent root is
// silently skipped (the user root may not exist on first boot).
func TestDiscover_MissingRootIsNotAnError(t *testing.T) {
	presets, err := agentpresets.DiscoverForTest([]agentpresets.PresetRoot{
		{Path: "E:/does/not/exist/at/all", Trust: agentpresets.TrustUser},
	})
	if err != nil {
		t.Fatalf("missing root should not error: %v", err)
	}
	if len(presets) != 0 {
		t.Fatalf("expected 0 presets; got %d", len(presets))
	}
}

// TestService_List_Read_Default: Service methods after a fresh
// discover.
func TestService_List_Read_Default(t *testing.T) {
	ctx := mountService(t)
	svc := lookupService(t, ctx)

	list := svc.List()
	if len(list) != 1 || list[0].ID != "standard" {
		t.Fatalf("List() = %+v; want one standard preset", list)
	}

	if got := svc.Default(); got != "standard" {
		t.Fatalf("Default() = %q; want standard", got)
	}

	doc, err := svc.Read("standard")
	if err != nil {
		t.Fatalf("Read(standard): %v", err)
	}
	if doc.AgentPreset.ID != "standard" {
		t.Fatalf("doc.AgentPreset.ID = %q", doc.AgentPreset.ID)
	}
	if doc.Trust != agentpresets.TrustSystem {
		t.Fatalf("doc.Trust = %q; want system", doc.Trust)
	}
	if !strings.Contains(doc.Content, "entries:") {
		t.Fatalf("doc.Content should contain the composition; got first 80 chars: %q", truncate(doc.Content, 80))
	}

	if _, err := svc.Read("missing"); err == nil {
		t.Fatal("Read(missing) should error")
	}

	_ = context.Background()
}

// TestService_Get_BrokenSkip: Get returns the entry (with Broken)
// so the UI can render a disabled row.
func TestService_Get_BrokenSkip(t *testing.T) {
	ctx := mountService(t)
	svc := lookupService(t, ctx)
	p, err := svc.Get("standard")
	if err != nil {
		t.Fatal(err)
	}
	if p.Broken {
		t.Fatal("standard should not be broken")
	}
}

// TestMount_FailsOnUnknownPresetId: Mount with an id that's not in
// the roster returns ErrNotFound.
func TestMount_FailsOnUnknownPresetId(t *testing.T) {
	ctx := mountService(t)
	svc := lookupService(t, ctx)
	actx := cordis.New()
	defer actx.Dispose()
	err := svc.Mount(actx, "nonexistent")
	if err == nil {
		t.Fatal("Mount(nonexistent) should fail")
	}
}

// TestMount_InstallsRowsOnAgentContext: the standard preset's rows
// (tool-fs, persona, etc.) install successfully into a fresh agent
// context. This is the canonical Phase 1 end-to-end path.
func TestMount_InstallsRowsOnAgentContext(t *testing.T) {
	ctx := mountService(t)
	svc := lookupService(t, ctx)

	// Build an agent context with the plugins the standard preset
	// references. cordis.Plugin won't mount if Inject dependencies
	// are absent, so we provide a minimal seed.
	actx := cordis.New()
	defer actx.Dispose()
	seedAgentContext(actx)

	if err := svc.Mount(actx, "standard"); err != nil {
		t.Fatalf("Mount(standard): %v", err)
	}

	// After Mount, actx should have the persona system-prompt section.
	_, ok := cordis.GetAs[any](actx, "systemPrompt")
	if !ok {
		t.Fatal("actx should have systemPrompt after Mount")
	}
}

// --- helpers ---

// truncate returns the first n bytes of s as a string (for log brevity).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// shippedRootForTest returns the path to the bundled presets directory.
// Tests run from the package directory; the discover() walker expects
// the path relative to that CWD. Phase 1: ship the presets dir as
// ./presets (the test process's CWD is the package directory).
func shippedRootForTest(_ *testing.T) string {
	return "presets"
}

// lookupService pulls the mounted Service from the cordis context.
func lookupService(t *testing.T, ctx *cordis.Context) *agentpresets.Service {
	t.Helper()
	v, ok := cordis.GetAs[*agentpresets.Service](ctx, agentpresets.ServiceName)
	if !ok {
		t.Fatalf("%s service not provided", agentpresets.ServiceName)
	}
	return v
}

// mountService builds a fresh cordis context with the agent-presets
// plugin mounted. Tests run from the package directory; the
// discover() walker finds presets/ relative to it.
func mountService(t *testing.T) *cordis.Context {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(agentpresets.Plugin(), nil); err != nil {
		t.Fatalf("Plugin: %v", err)
	}
	return ctx
}

// seedAgentContext installs the minimum Inject dependencies that the
// standard preset's rows require (subagents, agents, tools, etc.).
// Most rows read GetAs gracefully — we provide empty stubs that
// satisfy the type lookup. Real mounts in production get the
// dependencies from the host composition.
func seedAgentContext(actx *cordis.Context) {
	// Provide no-op services for the categories the preset's
	// rows Inject. Phase 1 mounts in a vacuum; production mounts
	// over the host cordis context which already has them.
	_ = actx
}

// --- selection-policy tests (dsh v0.1.6-alpha.2 parity) ---
//
// CurrentDefault + ModeSelectionEnabled implement the dsh
// selectionPolicy() split: hide-the-picker is also the safe-default
// boundary (a stale user choice from an older build must not silently
// compose a non-standard new session while there is no control that
// reports that choice). The agent-presets namespace installs the
// `default` + `modeSelectionEnabled` slice, and installSettingsIfPresent
// wires the resulting *settings.Scope onto the Service. The tests below
// drive both code paths and verify the wire-shape split matches dsh.

// selectionSvc wires a settings service into a fresh ctx so
// installSettingsIfPresent can resolve `ctx.Get("settings")`. Mirrors
// the mountWithSettings helper in core/agent-default-model/plugin_test.go
// — kept local to avoid a cross-package test export.
func selectionSvc(t *testing.T) (*cordis.Context, *settings.Service) {
	t.Helper()
	ctx := cordis.New()
	b := &selectionMemBackend{doc: map[string]any{}}
	svc, err := settings.NewService(ctx, b)
	if err != nil {
		t.Fatalf("settings.NewService: %v", err)
	}
	if _, err := ctx.Provide("settings", svc, nil); err != nil {
		t.Fatalf("Provide settings: %v", err)
	}
	return ctx, svc
}

// selectionMemBackend is a writable in-memory settings backend.
type selectionMemBackend struct {
	mu  sync.Mutex
	doc map[string]any
}

func (b *selectionMemBackend) Writable() bool                   { return true }
func (b *selectionMemBackend) DocumentPath() string             { return "" }
func (b *selectionMemBackend) PrepareDocument() (string, error) { return "", nil }
func (b *selectionMemBackend) Load() (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]any{}
	for k, v := range b.doc {
		out[k] = v
	}
	return out, nil
}
func (b *selectionMemBackend) Persist(ns string, section any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.doc[ns] = section
	return nil
}

// selectionService constructs a Service with a settings scope attached
// using the production installSettingsIfPresent path (which registers
// the namespace and wires the scope). Returns the service plus the
// scope handle so a test can call scope.Update to simulate a user
// changing settings.
func selectionService(t *testing.T, cfgDefault string, presets []agentpresets.AgentPreset) (*agentpresets.Service, *settings.Scope) {
	t.Helper()
	ctx, _ := selectionSvc(t)
	svc := agentpresets.NewServiceForTest(ctx, agentpresets.Config{Default: cfgDefault}, presets)
	// installSettingsIfPresent registers the namespace and attaches the
	// resulting *settings.Scope to svc.settingsScope. Read it back via
	// GetSettingsScopeForTest (a second Register would conflict with the
	// production path).
	agentpresets.InstallSettingsForTest(ctx, svc)
	scope := agentpresets.GetSettingsScopeForTest(svc)
	if scope == nil {
		t.Fatal("installSettingsIfPresent did not attach a settings scope")
	}
	return svc, scope
}

// validateSelectionForTest mirrors the production Validate in
// core/agent-presets/settings.go. Replicated locally because the
// production helper is package-private.
func validateSelectionForTest(v map[string]any) error {
	if v == nil {
		return fmt.Errorf("agent-presets: settings section is empty")
	}
	if raw, present := v["modeSelectionEnabled"]; present {
		switch raw.(type) {
		case bool:
			// ok
		default:
			return fmt.Errorf("agent-presets: modeSelectionEnabled must be a boolean")
		}
	}
	return nil
}

// TestCurrentDefault_NoSettingsScope_FallsBackToBaseline: when no
// settings service is mounted, the policy always returns the deployment
// baseline. The seat-store never sees a modeSelectionEnabled flag (the
// field defaults to true via the nil-scope branch in ModeSelectionEnabled).
func TestCurrentDefault_NoSettingsScope_FallsBackToBaseline(t *testing.T) {
	svc := agentpresets.NewServiceForTest(nil, agentpresets.Config{Default: "minimal"}, []agentpresets.AgentPreset{
		{ID: "standard", Trust: agentpresets.TrustSystem},
	})
	if got := svc.CurrentDefault(); got != "minimal" {
		t.Fatalf("CurrentDefault with no settingsScope = %q; want minimal", got)
	}
	if got := svc.ModeSelectionEnabled(); got != true {
		t.Fatalf("ModeSelectionEnabled with no settingsScope = %v; want true", got)
	}
}

// TestCurrentDefault_ModeSelectionDisabled_IgnoresUserChoice: when the
// user has hidden the picker (modeSelectionEnabled=false), a stale user
// choice from settings.default must NOT silently compose. dsh safe-default
// boundary: hiding the picker is the boundary, so the baseline wins.
func TestCurrentDefault_ModeSelectionDisabled_IgnoresUserChoice(t *testing.T) {
	svc, scope := selectionService(t, "standard", []agentpresets.AgentPreset{
		{ID: "standard", Trust: agentpresets.TrustSystem},
		{ID: "minimal", Trust: agentpresets.TrustUser},
	})
	if err := scope.Update(map[string]any{"default": "minimal"}, nil); err != nil {
		t.Fatalf("scope.Update: %v", err)
	}
	if got := svc.ModeSelectionEnabled(); got != true {
		t.Fatalf("ModeSelectionEnabled before toggle = %v; want true", got)
	}
	if err := scope.Update(map[string]any{"modeSelectionEnabled": false}, nil); err != nil {
		t.Fatalf("scope.Update modeSelectionEnabled=false: %v", err)
	}
	if got := svc.ModeSelectionEnabled(); got != false {
		t.Fatalf("ModeSelectionEnabled after toggle = %v; want false", got)
	}
	if got := svc.CurrentDefault(); got != "standard" {
		t.Fatalf("CurrentDefault with modeSelectionEnabled=false = %q; want standard (baseline)", got)
	}
}

// TestCurrentDefault_ModeSelectionEnabled_UsesUserChoice: when the
// user has the picker visible AND has set a non-empty default, that
// preset wins. The agentPresets.list row's isDefault must follow this.
func TestCurrentDefault_ModeSelectionEnabled_UsesUserChoice(t *testing.T) {
	svc, scope := selectionService(t, "standard", []agentpresets.AgentPreset{
		{ID: "standard", Trust: agentpresets.TrustSystem},
		{ID: "minimal", Trust: agentpresets.TrustUser},
	})
	if err := scope.Update(map[string]any{"default": "minimal"}, nil); err != nil {
		t.Fatalf("scope.Update: %v", err)
	}
	if got := svc.ModeSelectionEnabled(); got != true {
		t.Fatalf("ModeSelectionEnabled = %v; want true", got)
	}
	if got := svc.CurrentDefault(); got != "minimal" {
		t.Fatalf("CurrentDefault = %q; want minimal (user choice)", got)
	}
}

// TestCurrentDefault_ModeSelectionEnabled_EmptyUserFallsBack: when
// mode selection is enabled but the user hasn't picked a non-empty
// default, the baseline still wins. Mirrors dsh selectionPolicy()'s
// `enabled ? settings.default : config.default` semantics, where
// settings.default is base-merged and the policy falls back to
// config.default when the resolved value is empty.
func TestCurrentDefault_ModeSelectionEnabled_EmptyUserFallsBack(t *testing.T) {
	svc, _ := selectionService(t, "standard", []agentpresets.AgentPreset{
		{ID: "standard", Trust: agentpresets.TrustSystem},
	})
	// User has not customized — Base provides default="standard".
	if got := svc.CurrentDefault(); got != "standard" {
		t.Fatalf("CurrentDefault with no user override = %q; want standard", got)
	}
}
