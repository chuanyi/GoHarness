// End-to-end tests for the `glob` tool. These tests pin the dsh-parity
// argv shape and verify that running against the bundled ripgrep
// produces the right file list on a real temp tree. They replace the
// scattered shape assertions that lived in plugin_test.go (and that
// previously pinned the buggy `--files-with-matches --iglob PATTERN`
// shape — see commit history).
package toolfssearch_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	toolfssearch "go-harness/core/tool-fs-search"
)

// dshGlobVCSNames mirrors `GLOB_VCS_EXCLUDES` in dsh
// web-frontend/packages/fs/tool-fs-search/src/glob.ts. Each entry is
// emitted as TWO negated --glob flags (the bare form prunes the
// directory; the /** form still excludes contents when the search
// root is at or inside the directory).
var dshGlobVCSNames = []string{".git", ".svn", ".hg", ".bzr", ".jj", ".sl"}

// argvRecorder is a fake RipgrepSpawner that captures the argv the
// tool built. Tests assert on `argv` (the dsh-parity shape) and on
// `calls` (every tool invocation runs exactly one rg spawn).
type argvRecorder struct {
	calls int
	argv  []string
	cwd   string
	cfg   toolfssearch.Config
}

func (r *argvRecorder) Spawn(_ context.Context, _ string, argv []string, cwd string, cfg toolfssearch.Config, _ context.Context) (toolfssearch.RunResult, error) {
	r.calls++
	r.argv = append([]string(nil), argv...)
	r.cwd = cwd
	r.cfg = cfg
	// Return a zero-match fixture so classify() passes.
	src := toolfssearch.RunResultFixture(1, "", "", false)
	return toolfssearch.RunResultFromLike(src), nil
}

func skipIfNoVendoredRg(t *testing.T) {
	t.Helper()
	_, err := toolfssearch.ResolvePath()
	if errors.Is(err, toolfssearch.ErrUnsupported) {
		t.Skip("no vendored binary on this platform")
	}
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
}

// TestGlobTool_ArgvUsesFilesNotFilesWithMatches pins the rg mode flag.
// `--files-with-matches` requires a regex PATTERN; combined with the
// target path it makes rg treat the path as the regex (silent empty
// results / regex parse errors on Windows paths). The glob tool must
// use `--files` (a pure file-listing mode).
func TestGlobTool_ArgvUsesFilesNotFilesWithMatches(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(), // workdir — irrelevant for argv shape
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	if rec.calls != 1 {
		t.Fatalf("expected 1 spawn; got %d", rec.calls)
	}
	for i, a := range rec.argv {
		if a == "--files-with-matches" {
			t.Fatalf("argv[%d] must not be --files-with-matches (forces rg to interpret path as regex)", i)
		}
	}
	hasFiles := false
	for _, a := range rec.argv {
		if a == "--files" {
			hasFiles = true
		}
	}
	if !hasFiles {
		t.Fatalf("argv must contain --files; got %v", rec.argv)
	}
}

// TestGlobTool_ArgvHasGlobEqualsPattern pins the pattern-as-flag form.
// dsh uses `--glob=<value>` (combined); go-harness historically used
// `--iglob <value>` (separate), which confuses rg's parser when no
// `--regexp` is also given.
func TestGlobTool_ArgvHasGlobEqualsPattern(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	if !contains(rec.argv, "--glob=*.go") {
		t.Fatalf("argv must contain --glob=*.go; got %v", rec.argv)
	}
	// No standalone --iglob <value> pair (rg sees `--iglob <foo>` as
	// "--iglob filter" + "<foo> positional arg" — which becomes the
	// regex pattern).
	for i, a := range rec.argv {
		if a == "--iglob" {
			t.Fatalf("argv[%d] = --iglob must not appear (use --glob=<value> instead); got %v", i, rec.argv)
		}
	}
}

// TestGlobTool_ArgvHasDSHParityFlags pins the mode flags dsh glob.ts
// always emits: --sort=modified, --no-ignore, --hidden. Without
// --no-ignore rg skips .gitignore'd files; without --hidden rg skips
// dotfiles (which is rarely what the model wants for a workspace
// listing); without --sort=modified the result is alphabetical
// instead of recency-ordered, drifting from dsh behavior.
func TestGlobTool_ArgvHasDSHParityFlags(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	for _, want := range []string{"--sort=modified", "--no-ignore", "--hidden"} {
		if !contains(rec.argv, want) {
			t.Errorf("argv missing %s; got %v", want, rec.argv)
		}
	}
}

// TestGlobTool_ArgvHasVCSExcludes pins the per-VCS double-glob exclude.
// Each name gets a bare negated glob (prunes during traversal) and a
// /** form (still excludes contents when the search root is at or
// inside the directory — the bare form never matches root-prefixed
// paths in that case).
func TestGlobTool_ArgvHasVCSExcludes(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	for _, name := range dshGlobVCSNames {
		bare := "--glob=!**/" + name
		contents := "--glob=!**/" + name + "/**"
		if !contains(rec.argv, bare) {
			t.Errorf("argv missing VCS exclude %s; got %v", bare, rec.argv)
		}
		if !contains(rec.argv, contents) {
			t.Errorf("argv missing VCS exclude %s; got %v", contents, rec.argv)
		}
	}
}

// TestGlobTool_ArgvHasDoubleDashBeforePath pins that the model-supplied
// `path` rides behind a `--` separator so a leading-dash path can
// never be parsed as a flag, and so rg unambiguously treats the path
// as a positional argument rather than as a regex pattern.
func TestGlobTool_ArgvHasDoubleDashBeforePath(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	path := "some/relative/subtree"
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go", "path": path},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	dashIdx := indexOf(rec.argv, "--")
	if dashIdx < 0 {
		t.Fatalf("argv must contain -- separator before path; got %v", rec.argv)
	}
	if dashIdx+1 >= len(rec.argv) {
		t.Fatalf("-- must be followed by path; got %v", rec.argv)
	}
	if rec.argv[dashIdx+1] != path {
		t.Fatalf("argv[%d] (after --) must be path %q; got %q", dashIdx+1, path, rec.argv[dashIdx+1])
	}
}

// TestGlobTool_ArgvNoDoubleDashWhenPathAbsent pins that no `--` is
// emitted when no path is supplied (rg defaults to the cwd; injecting
// an empty `--` would confuse its parser).
func TestGlobTool_ArgvNoDoubleDashWhenPathAbsent(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	if contains(rec.argv, "--") {
		t.Fatalf("argv must not contain -- when no path is supplied; got %v", rec.argv)
	}
}

// TestGlobTool_HostilePatternInert pins that a model-controlled pattern
// rides as a literal argv element with no shell expansion — the
// dsh-parity invariant for every tool that hands user values to rg.
func TestGlobTool_HostilePatternInert(t *testing.T) {
	skipIfNoVendoredRg(t)
	rec := &argvRecorder{}
	_, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "$(touch pwned)", "path": "--evil"},
		t.TempDir(),
		nil,
		toolfssearch.DefaultConfig(),
		rec,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	if !contains(rec.argv, "--glob=$(touch pwned)") {
		t.Errorf("hostile pattern must ride as literal argv; got %v", rec.argv)
	}
	if !contains(rec.argv, "--evil") {
		t.Errorf("hostile path must ride as literal argv; got %v", rec.argv)
	}
}

// TestGlobTool_RunAgainstBundledRg is the live end-to-end test: it
// builds a temp tree, calls applyGlobTool through the live
// subprocess seam, and verifies the model-facing result contains the
// expected files (relative to the workdir) and excludes the VCS and
// hidden-rule noise.
//
// The test is gated on a vendored binary being available (windows/
// amd64 today; expand rgbin/ to enable more triples).
func TestGlobTool_RunAgainstBundledRg(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		t.Skip("live rg e2e only enabled on the windows/amd64 vendored triple today")
	}
	skipIfNoVendoredRg(t)

	// Build a temp tree.
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "main.go"))
	mustWrite(t, filepath.Join(root, "sub", "inner.go"))
	mustMkdir(t, filepath.Join(root, "sub", "deep"))
	mustWrite(t, filepath.Join(root, "sub", "deep", "leaf.go"))
	// A .git directory (should be excluded by VCS prunes).
	mustMkdir(t, filepath.Join(root, ".git"))
	mustWrite(t, filepath.Join(root, ".git", "HEAD"))
	// A hidden file (should be INCLUDED by --hidden).
	mustWrite(t, filepath.Join(root, ".dotfile.go"))
	// A non-matching file (should be filtered out by --glob=*.go).
	mustWrite(t, filepath.Join(root, "README.md"))

	// Live spawner: spawn the bundled rg directly via os/exec.
	rgPath, err := toolfssearch.ResolvePath()
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	spawner := liveRgSpawner{rgPath: rgPath}

	res, err := toolfssearch.ApplyGlobToolForTest(
		context.Background(),
		map[string]any{"pattern": "*.go", "path": root},
		root, // workdir == root, so all output paths are relative
		nil,
		toolfssearch.DefaultConfig(),
		spawner,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("Value must be a map; got %T", res.Value)
	}
	_, _ = m["root"].(string) // root is workdir-relative; "." is the dsh-correct value when target == cwd.
	rawPaths, ok := m["paths"].([]any)
	if !ok {
		t.Fatalf("paths must be []any; got %T (Render closure expects []any)", m["paths"])
	}
	got := make(map[string]bool, len(rawPaths))
	for _, p := range rawPaths {
		s, ok := p.(string)
		if !ok {
			t.Fatalf("paths[i] must be string; got %T", p)
		}
		got[s] = true
	}
	wantPaths := []string{
		"main.go",
		filepath.Join("sub", "inner.go"),
		filepath.Join("sub", "deep", "leaf.go"),
		".dotfile.go",
	}
	for _, want := range wantPaths {
		if !got[want] {
			t.Errorf("result missing %q; got %v", want, sortedKeys(got))
		}
	}
	// Confirm VCS prune worked.
	for p := range got {
		if strings.HasPrefix(p, ".git"+string(filepath.Separator)) || p == ".git" {
			t.Errorf("VCS directory leaked into result: %q", p)
		}
	}
	// Confirm pattern filter worked.
	for p := range got {
		if strings.HasSuffix(p, ".md") {
			t.Errorf("non-matching file leaked into result: %q", p)
		}
	}
}

// liveRgSpawner invokes the resolved rg binary directly via os/exec.
// This bypasses the cordis subprocess service so the e2e test does
// not have to spin up a full cordis graph; the production code path
// uses subprocess.Runtime, but the wire shape (argv + cwd) is what
// the test is actually pinning.
type liveRgSpawner struct {
	rgPath string
}

func (s liveRgSpawner) Spawn(
	_ context.Context,
	_ string,
	argv []string,
	cwd string,
	_ toolfssearch.Config,
	_ context.Context,
) (toolfssearch.RunResult, error) {
	// argv is [rgPath, --no-config, ...user, ...]
	// Replace the placeholder rgPath with the real one.
	argv[0] = s.rgPath
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "LC_ALL=C") // deterministic sort
	out, err := cmd.Output()
	res := toolfssearch.RunResult{}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			ec := ee.ExitCode()
			res.ExitCode = &ec
			res.Stderr = ee.Stderr
			return res, nil
		}
		return res, err
	}
	ec := 0
	res.ExitCode = &ec
	res.Stdout = out
	return res, nil
}

// --- small helpers ---

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func indexOf(haystack []string, needle string) int {
	for i, s := range haystack {
		if s == needle {
			return i
		}
	}
	return -1
}

func mustWrite(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// stable sort not required; alphabetical is fine for diagnostics.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}
