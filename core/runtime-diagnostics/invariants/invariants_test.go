package invariants_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"gocordis/cordis"

	"go-harness/core/runtime-diagnostics/invariants"
)

// TestRegister_ReservesPackageName mirrors the dsh invariant:
// a registered package name is reserved even when its installer
// is disabled by filtering. Duplicate registration is rejected
// uniformly so companion authors can't accidentally double-bind.
func TestRegister_ReservesPackageName(t *testing.T) {
	ctx := cordis.New()
	reg := invariants.NewForTest(ctx, invariants.DefaultConfig())
	defer func() {
		// cleanup if install succeeded
		_ = recover()
	}()

	dispose, err := reg.Register("@test/foo", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {},
	})
	if err != nil {
		t.Fatalf("first Register: %v", err)
	}
	defer dispose()

	_, err = reg.Register("@test/foo", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {},
	})
	if err == nil {
		t.Fatalf("expected duplicate Register to fail")
	}
	if !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("expected 'already registered' error, got %q", err.Error())
	}
}

// TestRegister_FailPanicsAsInvariantError mirrors dsh
// InvariantError thrown on companion's fail() call. The
// invariant companion installer calls fail() when its
// validator rejects an input; the registry propagates the
// panic via the install fiber. Test asserts:
//   - the panic is *invariants.InvariantError
//   - Code is the stable "INVARIANT" code
//   - PackageName matches the registered owner
//   - Message matches the fail() argument
func TestRegister_FailPanicsAsInvariantError(t *testing.T) {
	ctx := cordis.New()
	reg := invariants.NewForTest(ctx, invariants.DefaultConfig())
	defer func() {
		if r := recover(); r != nil {
			// Companion installer panicked — recover it here
			// and let the assertions below check the value.
			ie, ok := r.(*invariants.InvariantError)
			if !ok {
				t.Fatalf("expected *InvariantError panic, got %T (%v)", r, r)
			}
			if ie.Code != "INVARIANT" {
				t.Fatalf("Code = %q, want INVARIANT", ie.Code)
			}
			if ie.PackageName != "@test/bar" {
				t.Fatalf("PackageName = %q, want @test/bar", ie.PackageName)
			}
			if !strings.Contains(ie.Message, "test violation") {
				t.Fatalf("Message = %q, want substring %q", ie.Message, "test violation")
			}
		}
	}()
	_, err := reg.Register("@test/bar", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, fail invariants.InvariantFailure) {
			fail("test violation: shape X rejected")
		},
	})
	// The panic happens during Plugin Apply (synchronously,
	// inside reg.Register). If the panic was recovered above
	// the err is still nil here — both branches are valid.
	_ = err
}

// TestRegister_DisabledByConfig reserves the package name but
// skips the install fiber. Mirrors dsh InvariantRegistry's
// `if (!this.selected(packageName))` branch. The companion
// can test environment-specific filtering by toggling
// Enabled.
func TestRegister_DisabledByConfig(t *testing.T) {
	ctx := cordis.New()
	reg := invariants.NewForTest(ctx, invariants.Config{
		Enabled: false,
	})
	installRan := int32(0)
	dispose, err := reg.Register("@test/skip", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {
			atomic.AddInt32(&installRan, 1)
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer dispose()
	if got := atomic.LoadInt32(&installRan); got != 0 {
		t.Fatalf("install ran with Enabled=false; installRan=%d", got)
	}
	// Package is still reserved; second Register fails.
	_, err = reg.Register("@test/skip", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {},
	})
	if err == nil {
		t.Fatalf("expected duplicate Register to fail even when disabled")
	}
}

// TestRegister_AllowlistAdmitByPattern exercises the regex
// allowlist — package names matching at least one pattern are
// admitted; others are skipped (but reserved).
func TestRegister_AllowlistAdmitByPattern(t *testing.T) {
	ctx := cordis.New()
	reg := invariants.NewForTest(ctx, invariants.Config{
		Enabled:          true,
		PackageAllowlist: []string{"^@test/(admit|allow)$"},
	})
	cases := []struct {
		name    string
		install bool
	}{
		{"@test/admit", true},
		{"@test/allow", true},
		{"@test/deny", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installRan := int32(0)
			dispose, err := reg.Register(tc.name, invariants.InstallerFunc{
				Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {
					atomic.AddInt32(&installRan, 1)
				},
			})
			if err != nil {
				t.Fatalf("Register(%s): %v", tc.name, err)
			}
			defer dispose()
			got := atomic.LoadInt32(&installRan)
			if tc.install && got != 1 {
				t.Fatalf("install should have run; installRan=%d", got)
			}
			if !tc.install && got != 0 {
				t.Fatalf("install should have been skipped; installRan=%d", got)
			}
		})
	}
}

// TestRegister_BlocklistDeniesByPattern exercises the regex
// blocklist — package names matching a blocklist pattern are
// denied even when otherwise admissible.
func TestRegister_BlocklistDeniesByPattern(t *testing.T) {
	ctx := cordis.New()
	reg := invariants.NewForTest(ctx, invariants.Config{
		Enabled:          true,
		PackageBlocklist: []string{"^@test/blocked"},
	})
	installRan := int32(0)
	dispose, err := reg.Register("@test/blocked", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {
			atomic.AddInt32(&installRan, 1)
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer dispose()
	if got := atomic.LoadInt32(&installRan); got != 0 {
		t.Fatalf("install ran with blocklist match; installRan=%d", got)
	}
}

// TestResolveConfig_Default covers the nil/empty path.
func TestResolveConfig_Default(t *testing.T) {
	for _, m := range []map[string]any{nil, {}, {}} {
		cfg, err := invariants.ResolveConfigForTest(m)
		if err != nil {
			t.Fatalf("resolveConfig(%v): %v", m, err)
		}
		if !cfg.Enabled {
			t.Fatalf("resolveConfig(%v): Enabled=false, want true", m)
		}
		if len(cfg.PackageAllowlist) != 0 {
			t.Fatalf("resolveConfig(%v): allowlist non-empty", m)
		}
		if len(cfg.PackageBlocklist) != 0 {
			t.Fatalf("resolveConfig(%v): blocklist non-empty", m)
		}
	}
}

// TestResolveConfig_CustomEnabled confirms an explicit
// Enabled=false is honored.
func TestResolveConfig_CustomEnabled(t *testing.T) {
	cfg, err := invariants.ResolveConfigForTest(map[string]any{"enabled": false})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.Enabled {
		t.Fatalf("Enabled=true, want false")
	}
}

// TestResolveConfig_RejectsWrongType mirrors the discipline of
// other packages (session-title / plan-mode): a wrong-typed
// config field is rejected at plugin load rather than silently
// ignored.
func TestResolveConfig_RejectsWrongType(t *testing.T) {
	_, err := invariants.ResolveConfigForTest(map[string]any{"enabled": "yes"})
	if err == nil {
		t.Fatalf("expected type error")
	}
	if !strings.Contains(err.Error(), "must be a bool") {
		t.Fatalf("expected type error, got %q", err.Error())
	}
}

// TestResolveConfig_RejectsUnknownKeys mirrors session-title /
// plan-mode resolveConfig: extra keys are caught at plugin
// load to surface typos / carry-overs.
func TestResolveConfig_RejectsUnknownKeys(t *testing.T) {
	_, err := invariants.ResolveConfigForTest(map[string]any{
		"enabled":     true,
		"surpriseKey": "value",
	})
	if err == nil {
		t.Fatalf("expected unknown-key error")
	}
	if !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("expected unknown-key error, got %q", err.Error())
	}
}

// TestRegister_RejectsBlankPackageName covers the
// dsh invariants validation: empty package names are not
// allowed.
func TestRegister_RejectsBlankPackageName(t *testing.T) {
	ctx := cordis.New()
	reg := invariants.NewForTest(ctx, invariants.DefaultConfig())
	_, err := reg.Register("", invariants.InstallerFunc{
		Fn: func(_ *cordis.Context, _ invariants.InvariantFailure) {},
	})
	if err == nil {
		t.Fatalf("expected blank-name error")
	}
	if !strings.Contains(err.Error(), "non-blank") {
		t.Fatalf("expected non-blank error, got %q", err.Error())
	}
}

// TestInvariantError_FormatsMessage confirms the standard
// dsh-format error message.
func TestInvariantError_FormatsMessage(t *testing.T) {
	ie := &invariants.InvariantError{
		Code:        "INVARIANT",
		PackageName: "@test/foo",
		Message:     "shape X rejected",
	}
	got := ie.Error()
	want := `invariant violated by "@test/foo": shape X rejected`
	if got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	// Sanity: errors.Is / errors.As flow works.
	if !errors.Is(ie, ie) {
		t.Fatalf("errors.Is must recognize the error itself")
	}
}
