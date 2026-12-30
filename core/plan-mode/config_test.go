package planmode_test

import (
	"strings"
	"testing"

	planmode "go-harness/core/plan-mode"
)

// TestResolveConfig_Default covers the nil/empty path: the
// returned Config.Section is the dsh PlanModeConfig.section
// default (DefaultPlanExitPrompt). Plan mode without guidance
// is a silent no-op, so the default text is the dsh-bundle's own.
func TestResolveConfig_Default(t *testing.T) {
	for _, m := range []map[string]any{nil, {}, {}} {
		cfg, err := planmode.ResolveConfigForTest(m)
		if err != nil {
			t.Fatalf("resolveConfig(%v): %v", m, err)
		}
		if cfg.Section != planmode.DefaultPlanExitPrompt {
			t.Fatalf("resolveConfig(%v): section = %q, want default %q",
				m, cfg.Section, planmode.DefaultPlanExitPrompt)
		}
	}
}

// TestResolveConfig_CustomSection covers the deployment-override
// path: a non-empty string in the config map replaces the default.
func TestResolveConfig_CustomSection(t *testing.T) {
	cfg, err := planmode.ResolveConfigForTest(map[string]any{
		"section": "Custom deployment plan guidance.",
	})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.Section != "Custom deployment plan guidance." {
		t.Fatalf("section = %q, want custom", cfg.Section)
	}
}

// TestResolveConfig_RejectsEmpty mirrors dsh
// plan-mode/src/index.ts:105-107: a blank section text is rejected
// at plugin load. Plan mode without guidance is meaningless.
func TestResolveConfig_RejectsEmpty(t *testing.T) {
	_, err := planmode.ResolveConfigForTest(map[string]any{"section": ""})
	if err == nil {
		t.Fatalf("expected error for empty section, got nil")
	}
	if !strings.Contains(err.Error(), "non-empty") {
		t.Fatalf("expected non-empty error, got %q", err.Error())
	}
}

// TestResolveConfig_RejectsWrongType mirrors dsh
// plan-mode/src/index.ts:102-104: a non-string section is rejected.
func TestResolveConfig_RejectsWrongType(t *testing.T) {
	_, err := planmode.ResolveConfigForTest(map[string]any{"section": 42})
	if err == nil {
		t.Fatalf("expected error for non-string section, got nil")
	}
	if !strings.Contains(err.Error(), "must be a string") {
		t.Fatalf("expected type error, got %q", err.Error())
	}
}

// TestResolveConfig_RejectsUnknownKeys mirrors dsh
// plan-mode/src/index.ts:108-111: extra keys in the config map
// are rejected to surface typos / accidental carry-over from
// neighboring plugin configs.
func TestResolveConfig_RejectsUnknownKeys(t *testing.T) {
	_, err := planmode.ResolveConfigForTest(map[string]any{
		"section": "ok",
		"oopsKey": "extra",
	})
	if err == nil {
		t.Fatalf("expected error for unknown key, got nil")
	}
	if !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("expected unknown-key error, got %q", err.Error())
	}
}
