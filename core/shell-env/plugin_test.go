// Wire-shape + behavior tests for shell-env. The snapshot pins the
// public surface so future plugin contributors can rely on it.
package shellenv_test

import (
	"strings"
	"testing"

	"go-harness/core/shell-env"
)

// TestServiceNamePinned pins the cordis service key dsh consumers rely on.
func TestServiceNamePinned(t *testing.T) {
	if shellenv.ServiceName != "shellEnv" {
		t.Fatalf("ServiceName drift: %q", shellenv.ServiceName)
	}
	if shellenv.EnvPrefix != "DSH_" {
		t.Fatalf("EnvPrefix drift: %q", shellenv.EnvPrefix)
	}
	if shellenv.KeyHome != "DSH_HOME" {
		t.Fatalf("KeyHome drift: %q", shellenv.KeyHome)
	}
	if shellenv.KeyShell != "DSH_SHELL" {
		t.Fatalf("KeyShell drift: %q", shellenv.KeyShell)
	}
	if shellenv.KeySessionID != "DSH_SESSION_ID" {
		t.Fatalf("KeySessionID drift: %q", shellenv.KeySessionID)
	}
	if shellenv.KeyWebURL != "DSH_WEB_URL" {
		t.Fatalf("KeyWebURL drift: %q", shellenv.KeyWebURL)
	}
}

// TestCollectBuiltins verifies built-ins are always present (dsh:
// DSH_HOME, DSH_SHELL=1, optional DSH_SESSION_ID).
func TestCollectBuiltins(t *testing.T) {
	r := shellenv.NewRegistry("/harness/home")
	env := r.Collect(shellenv.Execution{SessionID: ""})
	if env[shellenv.KeyHome] != "/harness/home" {
		t.Errorf("DSH_HOME mismatch: %q", env[shellenv.KeyHome])
	}
	if env[shellenv.KeyShell] != "1" {
		t.Errorf("DSH_SHELL mismatch: %q", env[shellenv.KeyShell])
	}
	if _, ok := env[shellenv.KeySessionID]; ok {
		t.Errorf("DSH_SESSION_ID should be absent without session")
	}

	env = r.Collect(shellenv.Execution{SessionID: "sess-X"})
	if env[shellenv.KeySessionID] != "sess-X" {
		t.Errorf("DSH_SESSION_ID mismatch: %q", env[shellenv.KeySessionID])
	}
}

// TestRegisterValidatesName ensures a blank name fails (dsh validation).
func TestRegisterValidatesName(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	if _, err := r.Register(shellenv.Contributor{Name: "  "}); err == nil {
		t.Fatal("blank contributor name should fail")
	}
}

// TestRegisterValidatesKeyFormat ensures keys must match [A-Z][A-Z0-9_]*
// (dsh BASH_ENV_KEY_SUFFIX).
func TestRegisterValidatesKeyFormat(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	cases := []shellenv.Contributor{
		{Name: "x", Variables: map[string]shellenv.VariableMeta{
			"NOT_DSH": {Description: "bad"},
		}},
		{Name: "x", Variables: map[string]shellenv.VariableMeta{
			"DSH_1abc": {Description: "starts with digit"},
		}},
		{Name: "x", Variables: map[string]shellenv.VariableMeta{
			"DSH_lower": {Description: "lower"},
		}},
	}
	for _, c := range cases {
		if _, err := r.Register(c); err == nil {
			t.Errorf("Register(%+v) should have failed", c)
		}
	}
}

// TestRegisterRejectsReservedKeys ensures contributors cannot claim the
// registry-owned built-ins (dsh RESERVED_BASH_ENV_KEYS).
func TestRegisterRejectsReservedKeys(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	for _, k := range []string{shellenv.KeyHome, shellenv.KeyShell, shellenv.KeySessionID} {
		_, err := r.Register(shellenv.Contributor{
			Name: "rogue",
			Variables: map[string]shellenv.VariableMeta{
				k: {Description: "steal"},
			},
		})
		if err == nil {
			t.Errorf("Register(%q) should have failed (reserved)", k)
		}
	}
}

// TestRegisterDuplicateNameFails ensures two contributors with the same
// name fail (dsh: duplicate detection).
func TestRegisterDuplicateNameFails(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	c := shellenv.Contributor{
		Name: "same",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_FOO": {Description: "foo"},
		},
		Resolve: func(_ shellenv.Execution) map[string]string { return nil },
	}
	if _, err := r.Register(c); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if _, err := r.Register(c); err == nil {
		t.Fatal("duplicate contributor should fail")
	}
}

// TestRegisterDuplicateKeyFails ensures two contributors cannot own the
// same key (dsh keyOwners map).
func TestRegisterDuplicateKeyFails(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	if _, err := r.Register(shellenv.Contributor{
		Name: "a",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_FOO": {Description: "foo"},
		},
	}); err != nil {
		t.Fatalf("first: %v", err)
	}
	_, err := r.Register(shellenv.Contributor{
		Name: "b",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_FOO": {Description: "bar"},
		},
	})
	if err == nil {
		t.Fatal("duplicate key should fail")
	}
}

// TestDisposeReleasesKey ensures the disposer releases keys so a later
// Register can claim them.
func TestDisposeReleasesKey(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	dispose, err := r.Register(shellenv.Contributor{
		Name: "transient",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_TRANSIENT": {Description: "t"},
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := dispose(); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if _, err := r.Register(shellenv.Contributor{
		Name: "replacement",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_TRANSIENT": {Description: "t"},
		},
	}); err != nil {
		t.Fatalf("re-Register: %v", err)
	}
}

// TestCollectMergesContributors ensures Collect merges every contributor's
// resolved values (dsh collect sort).
func TestCollectMergesContributors(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	for _, name := range []string{"b", "a"} {
		name := name
		key := "DSH_" + strings.ToUpper(name)
		if _, err := r.Register(shellenv.Contributor{
			Name: name,
			Variables: map[string]shellenv.VariableMeta{
				key: {Description: name},
			},
			Resolve: func(_ shellenv.Execution) map[string]string {
				return map[string]string{key: "value-" + name}
			},
		}); err != nil {
			t.Fatalf("Register %s: %v", name, err)
		}
	}
	env := r.Collect(shellenv.Execution{})
	if env["DSH_A"] != "value-a" {
		t.Errorf("DSH_A mismatch: %v", env["DSH_A"])
	}
	if env["DSH_B"] != "value-b" {
		t.Errorf("DSH_B mismatch: %v", env["DSH_B"])
	}
}

// TestCollectSkipsUndeclaredReturnedKeys ensures a contributor returning
// a key it did not declare panics (dsh validation: "undeclared key").
func TestCollectSkipsUndeclaredReturnedKeys(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	_, err := r.Register(shellenv.Contributor{
		Name: "leaky",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_OK": {Description: "ok"},
		},
		Resolve: func(_ shellenv.Execution) map[string]string {
			return map[string]string{
				"DSH_OK":      "fine",
				"DSH_UNDECLD": "boom",
			}
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for undeclared key")
		}
	}()
	r.Collect(shellenv.Execution{})
}

// TestListEnumeratesDeclarations ensures List returns the declared keys
// sorted (dsh ShellEnvRegistry.list).
func TestListEnumeratesDeclarations(t *testing.T) {
	r := shellenv.NewRegistry("/h")
	if _, err := r.Register(shellenv.Contributor{
		Name: "vars",
		Variables: map[string]shellenv.VariableMeta{
			"DSH_B": {Description: "b"},
			"DSH_A": {Description: "a"},
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	list := r.List()
	if len(list) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(list))
	}
	if list[0].Key != "DSH_A" || list[1].Key != "DSH_B" {
		t.Fatalf("keys not sorted: %+v", list)
	}
}
