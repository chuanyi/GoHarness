package credentials

// credentials package tests (Phase B.9 boundary-management regression
// suite). Locks the wire shape of Resolved + Info (dto crossing the
// remote wire) and the Ref grammar used by credentials.describe /
// credentials.set / credentials.unset.

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestRefGrammar — dsh REF_PATTERN: `^[A-Za-z_][A-Za-z0-9_]*$`.
// Anything outside the grammar is treated as "not a ref name" rather
// than an error (dsh isCredentialRefName).
func TestRefGrammar(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"DEEPSEEK_API_KEY", true},
		{"MY_KEY_2", true},
		{"_underscore", true},
		{"a", true},
		{"1STARTS_WITH_DIGIT", false},
		{"WITH-DASH", false},
		{"WITH/SLASH", false},
		{"WITH SPACE", false},
		{"", false},
		{"WITH$DOLLAR", false},
	}
	for _, c := range cases {
		got := IsRefName(c.in)
		if got != c.want {
			t.Errorf("IsRefName(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestNewRef_BrandsAndValidates — wraps NewRef so the brand type carries
// the validated value.
func TestNewRef_BrandsAndValidates(t *testing.T) {
	r, err := NewRef("DEEPSEEK_API_KEY")
	if err != nil {
		t.Fatalf("NewRef valid: %v", err)
	}
	if string(r) != "DEEPSEEK_API_KEY" {
		t.Errorf("NewRef branding = %q", string(r))
	}

	_, err = NewRef("bad-name")
	if err == nil {
		t.Fatalf("NewRef should reject bad-name")
	}
	if !strings.Contains(err.Error(), "must match") {
		t.Errorf("error message = %q, want to mention grammar", err.Error())
	}
}

// TestInfo_WireShape — the wire-shape fields must serialize to the
// expected JSON keys (dsh CredentialInfo). Used by credentials.describe.
func TestInfo_WireShape(t *testing.T) {
	cases := []struct {
		in   Info
		want string
	}{
		{Info{Configured: true, Source: "env", Writable: true}, `{"configured":true,"source":"env","writable":true}`},
		{Info{Configured: false, Writable: false}, `{"configured":false,"writable":false}`},
		{Info{Configured: true, Source: "file", Writable: false}, `{"configured":true,"source":"file","writable":false}`},
	}
	for _, c := range cases {
		b, err := json.Marshal(c.in)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if string(b) != c.want {
			t.Errorf("Marshal(%+v) = %s, want %s", c.in, string(b), c.want)
		}
	}
}
