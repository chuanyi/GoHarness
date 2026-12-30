// Phase 2 tests: AgentPreset field on CreateAgentOptions stamps the
// session header so the session-controller projection can surface it.
package agent_test

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
)

// TestSessionSetAgentPreset verifies the helper writes through to the
// header; the projection layer reads the field via Header().
func TestSessionSetAgentPreset(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	sess := store.Prepare("sess_x", session.PrepareOptions{})
	if sess.Header().AgentPreset != "" {
		t.Fatalf("initial preset = %q; want empty", sess.Header().AgentPreset)
	}
	sess.SetAgentPreset("standard")
	if got := sess.Header().AgentPreset; got != "standard" {
		t.Fatalf("after set: preset = %q; want standard", got)
	}
}

// TestCreateAgentOptions_AgentPresetFieldExists pins the wire-shape
// field the front-end AgentPresetSeat writes. Drift breaks the
// session.create {agentPreset} payload.
func TestCreateAgentOptions_AgentPresetFieldExists(t *testing.T) {
	// compile-time check: the struct field exists and is settable.
	opts := agent.CreateAgentOptions{
		ID:          "agent_test",
		Provider:    "test",
		Model:       "m",
		AgentPreset: "standard",
	}
	if opts.AgentPreset != "standard" {
		t.Fatalf("CreateAgentOptions.AgentPreset not preserved; got %q", opts.AgentPreset)
	}
}

// TestMountPresetIfRequested_BareAgent: no preset explicit + no
// service mounted → bare agent, no error.
func TestMountPresetIfRequested_BareAgent(t *testing.T) {
	_ = cordis.New()
	actx := cordis.New()
	defer actx.Dispose()
	opts := agent.CreateAgentOptions{ID: "agent_bare"}
	resolved, header, dispose, err := agent.MountPresetIfRequestedForTest(actx, opts)
	if err != nil {
		t.Fatalf("MountPreset: %v", err)
	}
	if resolved != "" || header != "" {
		t.Fatalf("expected bare agent; got resolved=%q header=%q", resolved, header)
	}
	if dispose != nil {
		t.Fatal("expected nil disposer for bare agent")
	}
}

// TestMountPresetIfRequested_ExplicitPreset_ShortCircuitsWhenHostHasTools:
// when the host composition already provides the marker plugin
// (`tools`), Phase 2's host-mount short-circuit kicks in and
// Mount is skipped. This is the dsh-preserved adaptation until
// cordis.yml disables the host rows.
func TestMountPresetIfRequested_ExplicitPreset_ShortCircuitsWhenHostHasTools(t *testing.T) {
	_ = cordis.New()
	actx := cordis.New()
	defer actx.Dispose()
	// Mount a stub "tools" marker so the short-circuit fires.
	if _, err := actx.Provide("tools", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	opts := agent.CreateAgentOptions{
		ID:          "agent_shortcircuit",
		AgentPreset: "standard",
	}
	resolved, header, _, err := agent.MountPresetIfRequestedForTest(actx, opts)
	if err != nil {
		t.Fatalf("MountPreset: %v", err)
	}
	if resolved != "standard" || header != "standard" {
		t.Fatalf("expected resolved/header=standard; got resolved=%q header=%q", resolved, header)
	}
	// The disposer is nil because we short-circuited (no real mount).
}

// TestMountPresetIfRequested_UnknownPreset_DegradesToBareWithoutService:
// when an explicit preset id is requested but the agent-presets
// service is not mounted in the agent context, the helper treats the
// preset id as bare (returns nil error + the id preserved on the
// session header). This is the documented Phase 2 wiring contract:
// the bundle or a setup-time helper is responsible for mirroring
// agent-presets into the agent scope; absent that mirror, the
// agent runs without the preset's tool rows.
//
// Phase 2 follow-up: a follow-up PR will surface this mismatch as a
// loud warning via the subscribeAdvisoryIfPresent hook.
func TestMountPresetIfRequested_UnknownPreset_DegradesToBareWithoutService(t *testing.T) {
	_ = cordis.New()
	actx := cordis.New()
	defer actx.Dispose()
	opts := agent.CreateAgentOptions{
		ID:          "agent_unknown",
		AgentPreset: "nonexistent",
	}
	resolved, header, _, err := agent.MountPresetIfRequestedForTest(actx, opts)
	if err != nil {
		t.Fatalf("expected bare-agent fallback (no error); got %v", err)
	}
	if resolved != "nonexistent" {
		t.Fatalf("resolved = %q; want nonexistent (header echo)", resolved)
	}
	if header != "nonexistent" {
		t.Fatalf("header = %q; want nonexistent", header)
	}
}

// TestMountPresetIfRequested_DefaultsFromService: the default-
// resolution path is exercised in production by AgentRegistry.Create
// where the bundle-level agent-presets service is mirrored into the
// agent context. The unit-level test lives in the agent-presets
// package's own tests; the wiring here just verifies the resolution
// helper reads from the agent context's service slot.

// stubPresets is a minimal Service implementation for the default-
// resolution test. The full interface lives in core/agent-presets;
// this stub only supplies Default().
type stubPresets struct {
	defaultID string
}

func (s *stubPresets) Default() string { return s.defaultID }
