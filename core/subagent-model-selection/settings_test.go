// Wire-shape + behavior tests for the subagent-model-selection settings
// service. The snapshot pins the public surface (cordis service key,
// settings namespace, allowed-route schema) so tool-subagent's Phase B
// integration can rely on it.
package subagentmodelselection_test

import (
	"reflect"
	"strings"
	"sync"
	"testing"

	"gocordis/cordis"

	"go-harness/core/settings"
	"go-harness/core/subagent-model-selection"
)

// memBackend is the in-memory settings backend; mirrors the helper in
// agent-default-model/plugin_test.go.
type memBackend struct {
	mu  sync.Mutex
	doc map[string]any
}

func (b *memBackend) Writable() bool                   { return true }
func (b *memBackend) DocumentPath() string             { return "" }
func (b *memBackend) PrepareDocument() (string, error) { return "", nil }
func (b *memBackend) Load() (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]any{}
	for k, v := range b.doc {
		out[k] = v
	}
	return out, nil
}
func (b *memBackend) Persist(ns string, section any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.doc == nil {
		b.doc = map[string]any{}
	}
	b.doc[ns] = section
	return nil
}

// mountWithSettings wires settings + subagent-model-selection in
// dependency order so the Apply finds the settings service.
func mountWithSettings(t *testing.T, doc map[string]any, cfg map[string]any) (*cordis.Context, *subagentmodelselection.Service) {
	t.Helper()
	ctx := cordis.New()
	b := &memBackend{doc: doc}
	svc, err := settings.NewService(ctx, b)
	if err != nil {
		t.Fatalf("settings.NewService: %v", err)
	}
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "settings",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("settings", svc, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount settings: %v", err)
	}
	if _, err := ctx.Plugin(subagentmodelselection.Plugin(), cfg); err != nil {
		t.Fatalf("mount subagent-model-selection: %v", err)
	}
	got, ok := cordis.GetAs[*subagentmodelselection.Service](ctx, subagentmodelselection.ServiceName)
	if !ok {
		t.Fatalf("service %q not provided", subagentmodelselection.ServiceName)
	}
	return ctx, got
}

// mount wires the plugin into a fresh cordis context without a settings
// service — the Service still provides the composition-entry baseline.
func mount(t *testing.T, cfg map[string]any) (*cordis.Context, *subagentmodelselection.Service) {
	t.Helper()
	ctx := cordis.New()
	if _, err := ctx.Plugin(subagentmodelselection.Plugin(), cfg); err != nil {
		t.Fatalf("Plugin: %v", err)
	}
	svc, ok := cordis.GetAs[*subagentmodelselection.Service](ctx, subagentmodelselection.ServiceName)
	if !ok {
		t.Fatalf("service %q not provided", subagentmodelselection.ServiceName)
	}
	return ctx, svc
}

// TestPublicSurfacePinned pins the cordis service key, settings
// namespace, session event type, and projection key so downstream
// consumers (tool-subagent, session-controller) can rely on them.
func TestPublicSurfacePinned(t *testing.T) {
	if subagentmodelselection.ServiceName != "subagentModelSelection" {
		t.Fatalf("ServiceName drift: %q", subagentmodelselection.ServiceName)
	}
	// dsh 0.1.7: the browser's ui-settings-subagent card reads the profile
	// entry id "subagent-model-selection-settings".
	if subagentmodelselection.SettingsNamespace != "subagent-model-selection-settings" {
		t.Fatalf("SettingsNamespace drift: %q", subagentmodelselection.SettingsNamespace)
	}
	if subagentmodelselection.SessionEventType != "subagent/model-selection-policy" {
		t.Fatalf("SessionEventType drift: %q", subagentmodelselection.SessionEventType)
	}
	if subagentmodelselection.ProjectionKey != "subagentModelSelectionPolicy" {
		t.Fatalf("ProjectionKey drift: %q", subagentmodelselection.ProjectionKey)
	}
}

// TestCompositionEntryOnly verifies the no-settings path: composition
// entry alone drives Current().
func TestCompositionEntryOnly(t *testing.T) {
	cfg := map[string]any{
		"enabled": false,
		"allowedModels": []any{
			map[string]any{"provider": "p1", "model": "m1"},
		},
	}
	_, svc := mount(t, cfg)
	got := svc.Current()
	if got.Enabled {
		t.Fatal("expected composition entry enabled=false")
	}
	if !reflect.DeepEqual(got.AllowedModels, []subagentmodelselection.AllowedModelRoute{
		{Provider: "p1", Model: "m1"},
	}) {
		t.Fatalf("composition entry allowedModels = %#v", got.AllowedModels)
	}
	if svc.Policy() != nil {
		t.Fatal("disabled selection should yield nil policy")
	}
}

// TestPolicyRequiresEnabledAndRoutes verifies the dsh invariant: an
// enabled service with an empty allowed-list rejects the activation.
func TestPolicyRequiresEnabledAndRoutes(t *testing.T) {
	t.Run("enabled without routes fails registration", func(t *testing.T) {
		ctx := cordis.New()
		b := &memBackend{doc: map[string]any{}}
		svc, err := settings.NewService(ctx, b)
		if err != nil {
			t.Fatalf("settings.NewService: %v", err)
		}
		if _, err := ctx.Plugin(&cordis.Plugin{
			Name: "settings",
			Apply: func(c *cordis.Context, _ any) error {
				_, err := c.Provide("settings", svc, nil)
				return err
			},
		}, nil); err != nil {
			t.Fatalf("mount settings: %v", err)
		}
		f, err := ctx.Plugin(subagentmodelselection.Plugin(), map[string]any{
			"enabled": true,
			// allowedModels omitted — base defaults to [].
		})
		if err != nil {
			t.Fatalf("Plugin: %v", err)
		}
		if f.Err() == nil {
			t.Fatal("Apply should fail: enabled selection requires at least one allowed model")
		}
		if !strings.Contains(f.Err().Error(), "at least one allowed model") {
			t.Fatalf("error %q should mention the invariant", f.Err().Error())
		}
	})

	t.Run("disabled with empty routes succeeds", func(t *testing.T) {
		ctx := cordis.New()
		b := &memBackend{doc: map[string]any{}}
		svc, err := settings.NewService(ctx, b)
		if err != nil {
			t.Fatalf("settings.NewService: %v", err)
		}
		if _, err := ctx.Plugin(&cordis.Plugin{
			Name: "settings",
			Apply: func(c *cordis.Context, _ any) error {
				_, err := c.Provide("settings", svc, nil)
				return err
			},
		}, nil); err != nil {
			t.Fatalf("mount settings: %v", err)
		}
		if _, err := ctx.Plugin(subagentmodelselection.Plugin(), nil); err != nil {
			t.Fatalf("Plugin: %v", err)
		}
	})

	t.Run("enabled with routes succeeds and Policy() returns them", func(t *testing.T) {
		_, svc := mountWithSettings(t, map[string]any{}, map[string]any{
			"enabled": true,
			"allowedModels": []any{
				map[string]any{"provider": "p1", "model": "m1"},
				map[string]any{"provider": "p2", "model": "m2"},
			},
		})
		pol := svc.Policy()
		if pol == nil {
			t.Fatal("expected non-nil policy")
		}
		if !pol.IsAllowed("p1", "m1") || !pol.IsAllowed("p2", "m2") {
			t.Fatalf("policy should allow both routes; got %#v", pol)
		}
		if pol.IsAllowed("p3", "m3") {
			t.Fatal("policy should reject unlisted routes")
		}
	})
}

// TestCurrentReturnsUserOverlay verifies that a settings write is read
// back through Current without rebuilding the registration.
func TestCurrentReturnsUserOverlay(t *testing.T) {
	_, svc := mountWithSettings(t, map[string]any{}, map[string]any{
		"enabled": false,
		"allowedModels": []any{
			map[string]any{"provider": "p1", "model": "m1"},
		},
	})
	if svc.Current().Enabled {
		t.Fatal("baseline should be disabled")
	}
	if err := svc.SaveSelection(subagentmodelselection.Settings{
		Enabled: true,
		AllowedModels: []subagentmodelselection.AllowedModelRoute{
			{Provider: "p2", Model: "m2"},
		},
	}); err != nil {
		t.Fatalf("SaveSelection: %v", err)
	}
	got := svc.Current()
	if !got.Enabled {
		t.Fatal("user overlay should be enabled")
	}
	if !reflect.DeepEqual(got.AllowedModels, []subagentmodelselection.AllowedModelRoute{
		{Provider: "p2", Model: "m2"},
	}) {
		t.Fatalf("allowedModels = %#v", got.AllowedModels)
	}
	pol := svc.Policy()
	if pol == nil || !pol.IsAllowed("p2", "m2") {
		t.Fatalf("policy should mirror the user section; got %#v", pol)
	}
}

// TestUserSectionValidationRejectsEnabledEmpty verifies the write-time
// invariant: enabling selection with an empty route list fails.
func TestUserSectionValidationRejectsEnabledEmpty(t *testing.T) {
	_, svc := mountWithSettings(t, map[string]any{}, map[string]any{
		"enabled": false,
		"allowedModels": []any{
			map[string]any{"provider": "p1", "model": "m1"},
		},
	})
	err := svc.SaveSelection(subagentmodelselection.Settings{
		Enabled:       true,
		AllowedModels: nil,
	})
	if err == nil {
		t.Fatal("expected SaveSelection to reject enabled-with-no-routes")
	}
	if !strings.Contains(err.Error(), "at least one allowed model") {
		t.Fatalf("error %q should mention the invariant", err.Error())
	}
}

// TestSaveSelectionWithoutSettingsIsNoop mirrors
// agent-default-model's test: without a settings provider, SaveSelection
// silently succeeds (no-op) and Current keeps the composition entry.
func TestSaveSelectionWithoutSettingsIsNoop(t *testing.T) {
	_, svc := mount(t, map[string]any{
		"enabled": false,
		"allowedModels": []any{
			map[string]any{"provider": "p1", "model": "m1"},
		},
	})
	if err := svc.SaveSelection(subagentmodelselection.Settings{
		Enabled: true,
		AllowedModels: []subagentmodelselection.AllowedModelRoute{
			{Provider: "other", Model: "other"},
		},
	}); err != nil {
		t.Fatalf("SaveSelection: %v", err)
	}
	got := svc.Current()
	if got.Enabled {
		t.Fatal("composition entry should not have flipped")
	}
	if !reflect.DeepEqual(got.AllowedModels, []subagentmodelselection.AllowedModelRoute{
		{Provider: "p1", Model: "m1"},
	}) {
		t.Fatalf("composition entry changed: %#v", got.AllowedModels)
	}
}
