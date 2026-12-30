package credentialslocal

import (
	"os"
	"path/filepath"
	"testing"

	"go-harness/core/credentials"
)

// newProvider builds a Provider over a temp home with explicit env layers,
// bypassing the cordis plugin wiring.
func newProvider(t *testing.T, home string, inherited, project, user map[string]string) *Provider {
	t.Helper()
	p := &Provider{
		ctx:           nil,
		path:          filepath.Join(home, Filename),
		inherited:     inherited,
		dotenvProject: project,
		dotenvUser:    user,
		refs:          map[string]string{},
	}
	if inherited == nil {
		p.inherited = map[string]string{}
	}
	if project == nil {
		p.dotenvProject = map[string]string{}
	}
	if user == nil {
		p.dotenvUser = map[string]string{}
	}
	if err := p.loadInitial(); err != nil {
		t.Fatalf("loadInitial: %v", err)
	}
	return p
}

func TestLayeringPrecedence(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, Filename),
		[]byte("version: 1\nrefs:\n  DEEPSEEK_API_KEY: from-file\n  OTHER: file-other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := newProvider(t, home,
		map[string]string{"DEEPSEEK_API_KEY": "from-env"},
		map[string]string{"OTHER": "from-project", "PROJ_ONLY": "from-project"},
		map[string]string{"OTHER": "from-user", "USER_ONLY": "u"},
	)

	cases := []struct {
		ref, wantVal, wantSrc string
	}{
		{"DEEPSEEK_API_KEY", "from-env", "env"}, // inherited env wins over file
		{"OTHER", "file-other", "file"},         // file wins over .env layers
		{"PROJ_ONLY", "from-project", "project-env"},
		{"USER_ONLY", "u", "user-env"},
	}
	for _, c := range cases {
		got, ok := p.Resolve(credentials.Ref(c.ref))
		if !ok || got.Value != c.wantVal || got.Source != c.wantSrc {
			t.Errorf("Resolve(%s) = %+v ok=%v; want {%s %s}", c.ref, got, ok, c.wantVal, c.wantSrc)
		}
	}
	if _, ok := p.Resolve("ABSENT"); ok {
		t.Errorf("Resolve(ABSENT) should be unconfigured")
	}
}

func TestProjectEnvBeatsUserEnv(t *testing.T) {
	p := newProvider(t, t.TempDir(), nil,
		map[string]string{"K": "project"}, map[string]string{"K": "user"})
	got, _ := p.Resolve("K")
	if got.Value != "project" || got.Source != "project-env" {
		t.Errorf("got %+v; want project-env", got)
	}
}

func TestSetUnsetRoundTrip(t *testing.T) {
	home := t.TempDir()
	p := newProvider(t, home, nil, nil, nil)

	if err := p.Set("DEEPSEEK_API_KEY", "sk-123"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, ok := p.Resolve("DEEPSEEK_API_KEY")
	if !ok || got.Value != "sk-123" || got.Source != "file" {
		t.Fatalf("after Set: %+v ok=%v", got, ok)
	}
	// Persisted and re-parseable.
	fresh := newProvider(t, home, nil, nil, nil)
	if g, ok := fresh.Resolve("DEEPSEEK_API_KEY"); !ok || g.Value != "sk-123" {
		t.Fatalf("reload lost the value: %+v", g)
	}
	info := fresh.Describe("DEEPSEEK_API_KEY")
	if !info.Configured || info.Source != "file" || !info.Writable {
		t.Fatalf("Describe: %+v", info)
	}

	if err := p.Unset("DEEPSEEK_API_KEY"); err != nil {
		t.Fatalf("Unset: %v", err)
	}
	if _, ok := p.Resolve("DEEPSEEK_API_KEY"); ok {
		t.Fatalf("Unset left the value")
	}
}

func TestSetRejectsEmptyAndShadowed(t *testing.T) {
	p := newProvider(t, t.TempDir(),
		map[string]string{"SHADOWED": "env-val"}, nil, nil)

	if err := p.Set("ANY", ""); err == nil {
		t.Errorf("Set with empty value should fail")
	}
	if err := p.Set("SHADOWED", "x"); err == nil {
		t.Errorf("Set on an env-shadowed ref should fail")
	}
	if err := p.Unset("SHADOWED"); err == nil {
		t.Errorf("Unset on an env-shadowed ref should fail")
	}
}

func TestParseRejects(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, Filename)

	bad := []string{
		"DEEPSEEK_API_KEY: k\n",                 // pre-version flat layout
		"version: 2\nrefs:\n  K: v\n",           // wrong version
		"version: 1\nrefs:\n  K: v\nextra: y\n", // unknown top-level key
		"version: 1\nrefs:\n  bad-name: v\n",    // non-POSIX ref
		"version: 1\nrefs:\n  K: \"\"\n",        // empty value
		"version: 1\nrefs:\n  K: 5\n",           // non-string value
	}
	for _, text := range bad {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		p := &Provider{path: path, inherited: map[string]string{}, dotenvProject: map[string]string{}, dotenvUser: map[string]string{}, refs: map[string]string{}}
		if err := p.loadInitial(); err == nil {
			t.Errorf("expected parse failure for %q", text)
		}
	}
}

func TestMissingFileIsEmptyStore(t *testing.T) {
	p := newProvider(t, t.TempDir(), nil, nil, nil)
	if _, ok := p.Resolve("ANYTHING"); ok {
		t.Errorf("absent file should be an empty store")
	}
	if info := p.Describe("ANYTHING"); info.Configured {
		t.Errorf("Describe on empty store: %+v", info)
	}
}

func TestReadDotenv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	os.WriteFile(path, []byte("# comment\nexport A=1\nB = \"two\"\nC='three'\nbad-key=x\nEMPTY=\n"), 0o600)
	got := readDotenv(path)
	want := map[string]string{"A": "1", "B": "two", "C": "three"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q; want %q", k, got[k], v)
		}
	}
}
