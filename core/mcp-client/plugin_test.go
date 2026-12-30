package mcpclient

import (
	"strings"
	"testing"
)

func TestPublicToolName_CleanCase(t *testing.T) {
	got := PublicToolName("github", "create_issue")
	want := "mcp__github__create_issue"
	if got != want {
		t.Fatalf("clean case: got %q want %q", got, want)
	}
}

func TestPublicToolName_Hyphens(t *testing.T) {
	got := PublicToolName("git", "list-branches")
	want := "mcp__git__list-branches"
	if got != want {
		t.Fatalf("hyphens: got %q want %q", got, want)
	}
}

func TestPublicToolName_ReplacesInvalidChars(t *testing.T) {
	// When any character is replaced, dsh always appends the SHA-256
	// identity hash so distinct MCP identities never collapse. The
	// public name therefore contains the normalized form + a 12-hex
	// hash, not the bare replacement. The whole string stays under the
	// 64-char cap so no truncation is applied.
	got := PublicToolName("web", "fetch.html")
	if !strings.HasPrefix(got, "mcp__web__fetch_html_") {
		t.Fatalf("expected mcp__web__fetch_html_ prefix; got %q", got)
	}
	// Last 12 chars are the hex hash.
	hash := got[len(got)-HashLength:]
	for _, c := range hash {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) { //nolint:staticcheck // QF1001
			t.Fatalf("expected hex hash suffix; got %q in %q", string(c), got)
		}
	}
}

func TestPublicToolName_TruncatesWithHash(t *testing.T) {
	// Build a serverName/rawName pair whose joined form exceeds 64 chars.
	server := "a-very-long-server-name-with-many-chars"
	raw := strings.Repeat("x", 100)
	got := PublicToolName(server, raw)
	if len(got) != MaxPublicNameLength {
		t.Fatalf("truncated length: got %d want %d (name=%q)", len(got), MaxPublicNameLength, got)
	}
	if !strings.Contains(got, "_") {
		t.Fatalf("expected hash suffix separator; got %q", got)
	}
	// Last 13 chars are `_<12 hex>`.
	suffix := got[len(got)-13:]
	if suffix[0] != '_' {
		t.Fatalf("expected `_` separator before hash; suffix=%q", suffix)
	}
	for _, c := range suffix[1:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) { //nolint:staticcheck // QF1001
			t.Fatalf("expected lowercase hex; got %q in suffix %q", string(c), suffix)
		}
	}
}

func TestPublicToolName_DistinctIdentitiesNeverCollide(t *testing.T) {
	// Two pairs that sanitize to the same 64-char prefix must differ
	// in their hash suffix.
	server := "s"
	a := PublicToolName(server, strings.Repeat("a", 80))
	b := PublicToolName(server, strings.Repeat("b", 80))
	if a == b {
		t.Fatalf("collision: %q == %q", a, b)
	}
}

func TestPublicToolName_HashIsDeterministic(t *testing.T) {
	// The hash depends on (serverName, rawName) only; calling twice
	// produces the same result (HMR-swap invariant: same identity → same
	// public name → permission rules survive).
	server := "filesystem"
	raw := "read_file"
	first := PublicToolName(server, raw)
	second := PublicToolName(server, raw)
	if first != second {
		t.Fatalf("hash non-deterministic: %q vs %q", first, second)
	}
}

func TestPublicToolName_BoundaryAt64(t *testing.T) {
	// 64-char joined form: must NOT add a hash suffix.
	server := "ab"
	raw := strings.Repeat("c", 64-len("mcp__ab__"))
	got := PublicToolName(server, raw)
	if got != "mcp__ab__"+raw {
		t.Fatalf("64-char boundary: got %q", got)
	}
}

func TestParseConfig_Stdio(t *testing.T) {
	raw := map[string]any{
		"transport":  "stdio",
		"serverName": "fs",
		"command":    "npx",
		"args":       []any{"-y", "@modelcontextprotocol/server-filesystem", "/tmp"},
		"env": map[string]any{
			"FOO": "bar",
		},
	}
	cfg, err := ParseConfig(raw, "mcp-client")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Stdio == nil {
		t.Fatalf("expected stdio branch")
	}
	if cfg.Stdio.ServerName != "fs" {
		t.Fatalf("serverName: %q", cfg.Stdio.ServerName)
	}
	if cfg.Stdio.Command != "npx" {
		t.Fatalf("command: %q", cfg.Stdio.Command)
	}
	if cfg.Stdio.ToolCallTimeoutMs != DefaultToolCallTimeoutMs {
		t.Fatalf("default timeout: %d", cfg.Stdio.ToolCallTimeoutMs)
	}
	if cfg.Stdio.Env["FOO"] != "bar" {
		t.Fatalf("env.FOO: %q", cfg.Stdio.Env["FOO"])
	}
}

func TestParseConfig_StdioDefaultsByShape(t *testing.T) {
	// transport omitted but command present → stdio.
	raw := map[string]any{
		"serverName": "fs",
		"command":    "npx",
	}
	cfg, err := ParseConfig(raw, "mcp-client")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Stdio == nil {
		t.Fatalf("expected stdio branch")
	}
}

func TestParseConfig_StreamableHTTPDefaultsByShape(t *testing.T) {
	raw := map[string]any{
		"serverName": "web",
		"url":        "http://localhost:3000/mcp",
	}
	cfg, err := ParseConfig(raw, "mcp-client")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.StreamableHTTP == nil {
		t.Fatalf("expected streamable-http branch")
	}
	if cfg.StreamableHTTP.ToolCallTimeoutMs != DefaultToolCallTimeoutMs {
		t.Fatalf("default timeout: %d", cfg.StreamableHTTP.ToolCallTimeoutMs)
	}
}

func TestParseConfig_StdioMissingCommand(t *testing.T) {
	raw := map[string]any{
		"serverName": "fs",
	}
	_, err := ParseConfig(raw, "mcp-client")
	if err == nil {
		t.Fatalf("expected error for missing command")
	}
}

func TestParseConfig_BadServerName(t *testing.T) {
	raw := map[string]any{
		"serverName": "with spaces",
		"command":    "npx",
	}
	_, err := ParseConfig(raw, "mcp-client")
	if err == nil {
		t.Fatalf("expected error for bad serverName")
	}
}

func TestParseConfig_ReconnectPolicy(t *testing.T) {
	raw := map[string]any{
		"serverName": "fs",
		"command":    "npx",
		"reconnect": map[string]any{
			"enabled":        false,
			"initialDelayMs": 250,
			"maxDelayMs":     5000,
			"maxAttempts":    3,
		},
	}
	cfg, err := ParseConfig(raw, "mcp-client")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Stdio.Reconnect.Enabled == nil || *cfg.Stdio.Reconnect.Enabled != false {
		t.Fatalf("enabled: %v", cfg.Stdio.Reconnect.Enabled)
	}
	if *cfg.Stdio.Reconnect.InitialDelayMs != 250 {
		t.Fatalf("initial: %d", *cfg.Stdio.Reconnect.InitialDelayMs)
	}
}

func TestResolveReconnectPolicy_Defaults(t *testing.T) {
	p, err := ResolveReconnectPolicy(nil, "test")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !p.Enabled {
		t.Fatal("expected default enabled=true")
	}
	if p.InitialDelayMs != 500 || p.MaxDelayMs != 30_000 || p.MaxAttempts != 10 {
		t.Fatalf("defaults: %+v", p)
	}
}

func TestResolveReconnectPolicy_BadInitial(t *testing.T) {
	bad := 0
	_, err := ResolveReconnectPolicy(&ReconnectConfig{InitialDelayMs: &bad}, "test")
	if err == nil {
		t.Fatal("expected error for zero initial delay")
	}
}

func TestResolveReconnectPolicy_BadOrder(t *testing.T) {
	a, b := 1000, 500
	_, err := ResolveReconnectPolicy(&ReconnectConfig{InitialDelayMs: &a, MaxDelayMs: &b}, "test")
	if err == nil {
		t.Fatal("expected error for initial > max")
	}
}

func TestReserveServerName_Duplicate(t *testing.T) {
	scope := "scope-a"
	if err := reserveServerName(scope, "fs", "instance-1"); err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	defer releaseServerName(scope, "fs", "instance-1")

	if err := reserveServerName(scope, "fs", "instance-2"); err == nil {
		t.Fatal("expected duplicate error")
	}
}

func TestReserveServerName_SameInstanceIdempotent(t *testing.T) {
	scope := "scope-b"
	if err := reserveServerName(scope, "fs", "instance-1"); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := reserveServerName(scope, "fs", "instance-1"); err != nil {
		t.Fatalf("re-reserve same instance: %v", err)
	}
	releaseServerName(scope, "fs", "instance-1")
}

func TestReserveServerName_DifferentScopes(t *testing.T) {
	// Two scopes may share a serverName (dsh parity: independent Agent
	// scopes may reuse a namespace).
	if err := reserveServerName("scope-a", "fs", "instance-1"); err != nil {
		t.Fatalf("a: %v", err)
	}
	defer releaseServerName("scope-a", "fs", "instance-1")
	if err := reserveServerName("scope-b", "fs", "instance-2"); err != nil {
		t.Fatalf("b: %v", err)
	}
	defer releaseServerName("scope-b", "fs", "instance-2")
}

func TestScrubbedParentEnv_DropsCredentials(t *testing.T) {
	// Set a few ambient values; clear after the test so we don't leak.
	t.Setenv("MY_TOKEN_FOO", "secret")
	t.Setenv("MY_PASSWORD", "secret")
	t.Setenv("MY_API_KEY", "secret")
	t.Setenv("DSH_PROJECT", "should-be-dropped")
	t.Setenv("SAFE_VAR", "kept")

	env := scrubbedParentEnv()
	if _, ok := env["MY_TOKEN_FOO"]; ok {
		t.Fatal("MY_TOKEN_FOO should be dropped (substring match)")
	}
	if _, ok := env["MY_PASSWORD"]; ok {
		t.Fatal("MY_PASSWORD should be dropped")
	}
	if _, ok := env["MY_API_KEY"]; ok {
		t.Fatal("MY_API_KEY should be dropped")
	}
	if _, ok := env["DSH_PROJECT"]; ok {
		t.Fatal("DSH_PROJECT should be dropped")
	}
	if env["SAFE_VAR"] != "kept" {
		t.Fatalf("SAFE_VAR should be kept; got %q", env["SAFE_VAR"])
	}
}

func TestMergeChildEnv_OverrideWins(t *testing.T) {
	t.Setenv("SAFE_VAR", "ambient")
	out := mergeChildEnv(map[string]string{"SAFE_VAR": "override"})
	var saw string
	for _, kv := range out {
		if kv == "SAFE_VAR=override" {
			saw = kv
			break
		}
	}
	if saw == "" {
		t.Fatalf("expected override to win; got %v", out)
	}
}

func TestMergeChildEnv_ExtraAdded(t *testing.T) {
	out := mergeChildEnv(map[string]string{"NEW_VAR": "fresh"})
	var saw string
	for _, kv := range out {
		if kv == "NEW_VAR=fresh" {
			saw = kv
			break
		}
	}
	if saw == "" {
		t.Fatalf("expected NEW_VAR=fresh in %v", out)
	}
}

func TestDecodeInt(t *testing.T) {
	cases := []struct {
		name string
		m    map[string]any
		key  string
		want int
	}{
		{"int", map[string]any{"x": 42}, "x", 42},
		{"int64", map[string]any{"x": int64(42)}, "x", 42},
		{"float64", map[string]any{"x": float64(42.7)}, "x", 42},
		{"missing", map[string]any{}, "x", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodeInt(tc.m, tc.key); got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
}
