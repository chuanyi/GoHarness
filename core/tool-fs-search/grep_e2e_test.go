// End-to-end tests for the `grep` tool. Mirrors glob_e2e_test.go's
// dsh-parity argv shape pins. The grep tool's bug surface is
// narrower than glob's (it has an explicit `--regexp PATTERN` so rg
// never interprets the target as a regex), but it still misses the
// `--` separator — a `path: "-evil"` is parsed as an unknown flag.
package toolfssearch_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	toolfssearch "go-harness/core/tool-fs-search"
)

// TestGrepTool_ArgvUsesRegexpEquals pins dsh's combined form. rg
// accepts both `--regexp PATTERN` and `--regexp=PATTERN`, but dsh
// always emits the combined form; matching it here keeps the wire
// shape identical to the upstream tool.
func TestGrepTool_ArgvUsesRegexpEquals(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGrepToolForTest(
		context.Background(),
		map[string]any{"pattern": "func main"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGrepTool: %v", err)
	}
	if !contains(rec.argv, "--regexp=func main") {
		t.Fatalf("argv must contain --regexp=func main; got %v", rec.argv)
	}
	// And no standalone `--regexp PATTERN` pair.
	for i, a := range rec.argv {
		if a == "--regexp" {
			t.Fatalf("argv[%d] = --regexp must not appear (use --regexp=<value>); got %v", i, rec.argv)
		}
	}
}

// TestGrepTool_ArgvHasDoubleDashBeforePath pins the `--` separator so
// a `path: "-evil"` rides as a literal path rather than being parsed
// as an unknown flag by rg. dsh glob.ts and grep.ts both always emit
// this separator; the historical go-harness code only put the bare
// path at the end of argv.
func TestGrepTool_ArgvHasDoubleDashBeforePath(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	path := "some/relative/subtree"
	_, err := toolfssearch.ApplyGrepToolForTest(
		context.Background(),
		map[string]any{"pattern": "func main", "path": path},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGrepTool: %v", err)
	}
	dashIdx := indexOf(rec.argv, "--")
	if dashIdx < 0 {
		t.Fatalf("argv must contain -- separator before path; got %v", rec.argv)
	}
	if rec.argv[dashIdx+1] != path {
		t.Fatalf("argv[%d] (after --) must be path %q; got %q", dashIdx+1, path, rec.argv[dashIdx+1])
	}
}

// TestGrepTool_ArgvIncludeAsGlobEquals pins the include-flag shape.
// dsh grep.ts uses `--glob=<value>` (combined) when include is given.
func TestGrepTool_ArgvIncludeAsGlobEquals(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGrepToolForTest(
		context.Background(),
		map[string]any{"pattern": "func main", "include": "*.go"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGrepTool: %v", err)
	}
	if !contains(rec.argv, "--glob=*.go") {
		t.Fatalf("argv must contain --glob=*.go when include is given; got %v", rec.argv)
	}
	for i, a := range rec.argv {
		if a == "--glob" {
			t.Fatalf("argv[%d] = --glob must not appear (use --glob=<value>); got %v", i, rec.argv)
		}
	}
}

// TestGrepTool_HostilePatternInert pins that a model-controlled pattern
// rides as a literal argv element with no shell expansion.
func TestGrepTool_HostilePatternInert(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGrepToolForTest(
		context.Background(),
		map[string]any{"pattern": "$(touch pwned)", "path": "--evil"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGrepTool: %v", err)
	}
	if !contains(rec.argv, "--regexp=$(touch pwned)") {
		t.Errorf("hostile pattern must ride as literal argv; got %v", rec.argv)
	}
	if !contains(rec.argv, "--evil") {
		t.Errorf("hostile path must ride as literal argv; got %v", rec.argv)
	}
}

// TestGrepTool_RunAgainstBundledRg is the live end-to-end test:
// builds a temp tree with known matches, calls applyGrepTool
// through the live subprocess seam, and verifies the model-facing
// result contains the expected matches with dsh-parity shape.
func TestGrepTool_RunAgainstBundledRg(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		t.Skip("live rg e2e only enabled on the windows/amd64 vendored triple today")
	}
	skipIfNoVendoredRg(t)

	// Build a temp tree with known matches.
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "alpha.go"))
	if err := os.WriteFile(filepath.Join(root, "alpha.go"), []byte("package alpha\n\nfunc Foo() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "beta.go"), []byte("package beta\n\nfunc Bar() {}\n\nfunc Baz() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(root, "sub"))
	if err := os.WriteFile(filepath.Join(root, "sub", "gamma.go"), []byte("package sub\n\nfunc Foo() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rgPath, err := toolfssearch.ResolvePath()
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	spawner := liveRgSpawner{rgPath: rgPath}

	res, err := toolfssearch.ApplyGrepToolForTest(
		context.Background(),
		map[string]any{"pattern": "func", "path": root},
		root,
		nil,
		toolfssearch.DefaultConfig(),
		spawner,
	)
	if err != nil {
		t.Fatalf("applyGrepTool: %v", err)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("Value must be a map; got %T", res.Value)
	}
	rawMatches, ok := m["matches"].([]any)
	if !ok {
		t.Fatalf("matches must be []any; got %T", m["matches"])
	}
	got := make(map[string]int, len(rawMatches))
	for _, m := range rawMatches {
		rec, ok := m.(map[string]any)
		if !ok {
			t.Fatalf("match must be map[string]any; got %T", m)
		}
		path, _ := rec["path"].(string)
		got[path]++
	}
	// Expect Foo in alpha.go (1), Bar+Baz in beta.go (2), Foo in sub/gamma.go (1).
	wantCounts := map[string]int{
		"alpha.go":                       1,
		"beta.go":                        2,
		filepath.Join("sub", "gamma.go"): 1,
	}
	for path, want := range wantCounts {
		if got[path] != want {
			t.Errorf("matches[%q] = %d, want %d (full got: %v)", path, got[path], want, got)
		}
	}
	if len(got) != len(wantCounts) {
		t.Errorf("got %d files with matches, want %d (full got: %v)", len(got), len(wantCounts), got)
	}
}
