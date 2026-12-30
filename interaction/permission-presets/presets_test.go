package presets

import (
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	approval "go-harness/interaction/user-approval"
)

func newService(t *testing.T) (*cordis.Context, *Service, *session.Session) {
	t.Helper()
	ctx := cordis.New()
	ss := session.NewStore(ctx)
	sess := ss.Prepare("agent_1", session.PrepareOptions{})
	pol := sandboxpolicy.NewPolicy(ctx, ss)
	app := approval.New(ctx, ss)
	return ctx, New(ctx, ss, pol, app), sess
}

func TestApplyPresetReadOnly(t *testing.T) {
	ctx, svc, sess := newService(t)
	fired := 0
	if _, err := cordis.On(ctx, PresetEvent, func(p PresetPayload) {
		if p.Preset == PresetReadOnly {
			fired++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyPreset("agent_1", PresetReadOnly); err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("permission/preset fired %d times, want 1", fired)
	}
	// sandbox 模式 read-only + approval 策略 ask（dsh 默认组合：提权仍可询问）。
	if got := svc.sandbox.ModeFor("agent_1"); got != sandboxpolicy.ModeReadOnly {
		t.Fatalf("sandbox mode = %q", got)
	}
	if got := svc.approval.PolicyFor("agent_1"); got != approval.PolicyAsk {
		t.Fatalf("approval policy = %q, want ask", got)
	}
	// 持久化事件齐全：sandbox/mode、approval/policy、permission/preset。
	var types []string
	for _, ev := range sess.Events() {
		types = append(types, ev.Type)
	}
	for _, want := range []string{"sandbox/mode", "approval/policy", "permission/preset"} {
		found := false
		for _, ty := range types {
			if ty == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing durable event %s in %v", want, types)
		}
	}
}

func TestApplyPresetWorkspaceWriteRestoresAsk(t *testing.T) {
	_, svc, _ := newService(t)
	if err := svc.ApplyPreset("agent_1", PresetReadOnly); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyPreset("agent_1", PresetWorkspaceWrite); err != nil {
		t.Fatal(err)
	}
	if got := svc.sandbox.ModeFor("agent_1"); got != sandboxpolicy.ModeWorkspaceWrite {
		t.Fatalf("sandbox mode = %q", got)
	}
	if got := svc.approval.PolicyFor("agent_1"); got != approval.PolicyAsk {
		t.Fatalf("approval policy = %q, want ask", got)
	}
}

func TestApplyPresetUnknownRejected(t *testing.T) {
	_, svc, _ := newService(t)
	if err := svc.ApplyPreset("agent_1", "nope"); err == nil || !strings.Contains(err.Error(), "unknown preset") {
		t.Fatalf("unknown preset: %v", err)
	}
}

// dsh 0.1.7 PermissionCatalog: {options, defaultOptions, defaultPreset}; the
// General Settings permission row renders from it. Custom is never an option.
func TestCatalogShape(t *testing.T) {
	_, s, _ := newService(t)
	c := s.Catalog()
	opts, _ := c["options"].([]map[string]any)
	defs, _ := c["defaultOptions"].([]map[string]any)
	if len(opts) != len(presetNames()) || len(defs) != len(opts) {
		t.Fatalf("catalog options = %d / defaults = %d, want %d each", len(opts), len(defs), len(presetNames()))
	}
	for i, name := range presetNames() {
		if opts[i]["value"] != name || opts[i]["name"] == "" {
			t.Fatalf("option %d = %v, want value %q with a name", i, opts[i], name)
		}
	}
	if c["defaultPreset"] != PresetWorkspaceWrite {
		t.Fatalf("defaultPreset = %v", c["defaultPreset"])
	}
}
