package mcpclient

import "testing"

func TestExpandEnvMap_Basic(t *testing.T) {
	t.Setenv("MY_API_KEY", "secret")
	t.Setenv("OTHER", "value")
	in := map[string]string{
		"MINIMAX_API_KEY": "${MY_API_KEY}",
		"LITERAL":         "no-expansion",
		"MIXED":           "before-${OTHER}-after",
		"SHORT":           "$OTHER",
	}
	out := expandEnvMap(in)
	if out["MINIMAX_API_KEY"] != "secret" {
		t.Fatalf("MINIMAX_API_KEY: got %q want %q", out["MINIMAX_API_KEY"], "secret")
	}
	if out["LITERAL"] != "no-expansion" {
		t.Fatalf("LITERAL must not be touched: got %q", out["LITERAL"])
	}
	if out["MIXED"] != "before-value-after" {
		t.Fatalf("MIXED: got %q", out["MIXED"])
	}
	if out["SHORT"] != "value" {
		t.Fatalf("SHORT ($OTHER form): got %q", out["SHORT"])
	}
}

func TestExpandEnvMap_MissingExpandsToEmpty(t *testing.T) {
	// Undefined variables expand to empty string (os.ExpandEnv semantics).
	// Users who intentionally inject empty placeholders rely on this.
	in := map[string]string{"X": "${DEFINITELY_NOT_SET_xyz}"}
	out := expandEnvMap(in)
	if out["X"] != "" {
		t.Fatalf("expected empty string for unset var; got %q", out["X"])
	}
}

func TestExpandEnvMap_NilAndEmpty(t *testing.T) {
	if got := expandEnvMap(nil); got != nil {
		t.Fatalf("nil in should return nil; got %v", got)
	}
	if got := expandEnvMap(map[string]string{}); len(got) != 0 {
		t.Fatalf("empty in should return empty; got %v", got)
	}
}
