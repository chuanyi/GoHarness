package typertregistry_test

import (
	"sort"
	"testing"

	typertregistry "go-harness/host/typert/registry"
)

// TestRegistrySnapshot covers the registry's three core ops: Register
// (with both forms of method), Snapshot (immutable copy), and
// PrivilegedMethods (the gateway.authorized input).
//
// This is a unit test of the registry type itself — it does NOT exercise
// the cordis plugin cascade. The boot-time wire-shape snapshot test
// (typert-gateway/wire_shape_test.go) drives a real mini-cordis and
// reads what controllers actually registered.
func TestRegistrySnapshot(t *testing.T) {
	r := typertregistry.NewRegistry()
	if err := r.Register(&typertregistry.RemoteDescriptor{
		Method:     "session.create",
		Namespace:  "session",
		Kind:       typertregistry.RemoteUnary,
		Privileged: false,
		Summary:    "create a new session",
	}); err != nil {
		t.Fatalf("Register session.create: %v", err)
	}
	if err := r.Register(&typertregistry.RemoteDescriptor{
		Method:     "settings.update",
		Namespace:  "settings",
		Kind:       typertregistry.RemoteUnary,
		Privileged: true,
		Summary:    "patch a settings namespace",
	}); err != nil {
		t.Fatalf("Register settings.update: %v", err)
	}
	if err := r.Register(&typertregistry.RemoteDescriptor{
		Method:     "session/control",
		Namespace:  "session",
		Kind:       typertregistry.RemoteStream,
		Privileged: false,
		Summary:    "session control stream",
	}); err != nil {
		t.Fatalf("Register session/control: %v", err)
	}

	// Snapshot should include canonical methods (deduped).
	snap := r.Snapshot()
	methods := sortedKeys(snap)
	wantCanonical := []string{
		"session.create",
		"session/control",
		"settings.update",
	}
	for _, w := range wantCanonical {
		if !contains(methods, w) {
			t.Errorf("snapshot missing canonical %q; got %v", w, methods)
		}
	}

	// Methods() returns ALL forms (canonical + alias).
	allMethods := r.Methods()
	wantAll := []string{
		"session.create", "session/create",
		"session/control",
		"settings.update", "settings/update",
	}
	for _, w := range wantAll {
		if !contains(allMethods, w) {
			t.Errorf("Methods() missing %q; got %v", w, allMethods)
		}
	}

	// PrivilegedMethods should include settings.update (both forms) but
	// not session.create.
	priv := r.PrivilegedMethods()
	if !priv["settings.update"] {
		t.Errorf("privileged set missing settings.update: %v", priv)
	}
	if !priv["settings/update"] {
		t.Errorf("privileged set missing settings/update (slash form): %v", priv)
	}
	if priv["session.create"] {
		t.Errorf("privileged set should not contain session.create")
	}
}

// TestRegisterValidation confirms bad inputs return errors.
func TestRegisterValidation(t *testing.T) {
	r := typertregistry.NewRegistry()
	if err := r.Register(nil); err == nil {
		t.Errorf("Register(nil) should fail")
	}
	if err := r.Register(&typertregistry.RemoteDescriptor{}); err == nil {
		t.Errorf("Register without Method should fail")
	}
}

// TestAliasCanonical verifies both "a.b" and "a/b" forms are exposed by
// the registry — Snapshot shows the canonical; Methods shows both.
func TestAliasCanonical(t *testing.T) {
	r := typertregistry.NewRegistry()
	d := &typertregistry.RemoteDescriptor{
		Method: "a.b", Namespace: "x", Kind: typertregistry.RemoteUnary, Privileged: true,
	}
	_ = r.Register(d)

	snap := r.Snapshot()
	if len(snap) != 1 {
		t.Errorf("snapshot should be deduped; got %d entries", len(snap))
	}
	if snap[0].Method != "a.b" {
		t.Errorf("snapshot canonical should be 'a.b'; got %q", snap[0].Method)
	}

	allMethods := r.Methods()
	if !contains(allMethods, "a.b") || !contains(allMethods, "a/b") {
		t.Errorf("Methods should include both 'a.b' and 'a/b'; got %v", allMethods)
	}

	// PrivilegedMethods returns the alias form too.
	priv := r.PrivilegedMethods()
	if !priv["a.b"] || !priv["a/b"] {
		t.Errorf("PrivilegedMethods should include both forms; got %v", priv)
	}
}

// helpers.

func sortedKeys(snap []*typertregistry.RemoteDescriptor) []string {
	out := make([]string, 0, len(snap))
	for _, d := range snap {
		out = append(out, d.Method)
	}
	sort.Strings(out)
	return out
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
