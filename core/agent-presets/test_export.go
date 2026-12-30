package agentpresets

import (
	"os"
	"path/filepath"

	"gocordis/cordis"

	"go-harness/core/settings"
)

// DiscoverForTest exposes the package-private discover() for the
// _test package. Production callers go through Plugin.apply which
// resolves roots + discovers internally.
func DiscoverForTest(roots []PresetRoot) ([]AgentPreset, error) {
	return discover(roots)
}

// NewServiceForTest exposes the package-private newService() for the
// _test package. Production callers go through Plugin.apply which
// wires ctx + cfg + presets from cordis.yml.
func NewServiceForTest(ctx *cordis.Context, cfg Config, presets []AgentPreset) *Service {
	return newService(ctx, cfg, presets)
}

// InstallSettingsForTest exposes the package-private
// installSettingsIfPresent() for the _test package. Production
// callers go through Plugin.apply.
func InstallSettingsForTest(ctx *cordis.Context, svc *Service) {
	installSettingsIfPresent(ctx, svc)
}

// AttachSettingsScopeForTest assigns a settings.Scope to the service
// for selection-policy testing. The production path goes through
// installSettingsIfPresent which assigns the scope returned by
// settingsSvc.Register. The test_export lets the _test package
// install a scope obtained from a parallel Register call so the test
// can drive scope.Update against the same scope the Service reads.
func AttachSettingsScopeForTest(svc *Service, scope *settings.Scope) {
	svc.mu.Lock()
	svc.settingsScope = scope
	svc.mu.Unlock()
}

// GetSettingsScopeForTest reads the settingsScope attached by
// InstallSettingsForTest so the test can drive scope.Update against
// the same scope the Service reads.
func GetSettingsScopeForTest(svc *Service) *settings.Scope {
	svc.mu.RLock()
	defer svc.mu.RUnlock()
	return svc.settingsScope
}

// Test-only file helpers. Production callers must not depend on these.

// MustMkdir is the test-only mkdir helper (uppercase so the
// external _test package can call it).
func MustMkdir(t testingT, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

// MustWriteFile is the test-only write helper.
func MustWriteFile(t testingT, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ShippedPresetRootForTest returns the bundled presets directory
// relative to the test's working directory (the package directory).
func ShippedPresetRootForTest() string {
	return filepath.Join("..", "..", "..", "core", "agent-presets", "presets")
}

// testingT is the minimal testing.T surface the helpers above need.
type testingT interface {
	Helper()
	Fatalf(format string, args ...any)
}
