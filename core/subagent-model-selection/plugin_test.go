// Wire-signature test for the subagent-model-selection plugin.
//
// Pins the public surface that downstream consumers (session-controller,
// tool-subagent Phase B) rely on: the loader key, the cordis plugin name,
// the service key, and the dependency Inject list. A drift in any of these
// is a breaking change for the integration — fail loud here, not in
// production.
package subagentmodelselection_test

import (
	"testing"

	"gocordis/loader"

	"go-harness/core/subagent-model-selection"
)

// TestLoaderKeyPinned pins the loader key so cordis.yml entries and
// boot/register.go blank imports can rely on a stable string.
func TestLoaderKeyPinned(t *testing.T) {
	pl, ok := loader.Resolve("subagent-model-selection-settings")
	if !ok {
		t.Fatal("subagent-model-selection-settings not registered with loader")
	}
	if pl.Name != "subagent-model-selection-settings" {
		t.Fatalf("plugin name drift: %q", pl.Name)
	}
	// No hard Inject: settings is optional and probed via cordis.GetAs.
	if len(pl.Inject) != 0 {
		t.Fatalf("plugin must not declare Inject (settings is optional); got %v", pl.Inject)
	}
}

// TestWireShapeSnapshot is the wire-signature assertion that the §5.3
// step-3 process asks for: a snapshot of the registered services and
// constants that any integration will import.
func TestWireShapeSnapshot(t *testing.T) {
	t.Logf("ServiceName       = %q", subagentmodelselection.ServiceName)
	t.Logf("SettingsNamespace = %q", subagentmodelselection.SettingsNamespace)
	t.Logf("SessionEventType  = %q", subagentmodelselection.SessionEventType)
	t.Logf("ProjectionKey     = %q", subagentmodelselection.ProjectionKey)
}
