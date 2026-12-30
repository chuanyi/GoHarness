// Behavior + wire-shape tests for tool-fs-search.
package toolfssearch_test

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"

	toolfssearch "go-harness/core/tool-fs-search"
	"go-harness/core/tool-fs-search/rgbin"
)

// TestLoaderKeyPinned pins the cordis.yml entry / loader key.
func TestLoaderKeyPinned(t *testing.T) {
	if toolfssearch.LoaderName != "tool-fs-search" {
		t.Fatalf("LoaderName drift: %q", toolfssearch.LoaderName)
	}
}

// TestRipgrepBinary_ResolvedOnVendoredPlatform verifies that on a
// vendored platform the compressed binary is present; on a non-vendored
// platform it is absent and ResolvePath returns ErrUnsupported.
func TestRipgrepBinary_ResolvedOnVendoredPlatform(t *testing.T) {
	vendored := runtime.GOOS == "windows" && runtime.GOARCH == "amd64"
	if vendored && !rgbin.Available() {
		t.Fatal("windows/amd64 is documented as vendored but binary is empty")
	}
	if !vendored && rgbin.Available() {
		t.Fatalf("unexpected binary bytes on non-vendored platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
}

// TestResolvePath_ExtractsBinaryToTempdir: on a vendored platform
// the resolved path points at an existing, executable file. On a
// non-vendored platform the call returns ErrUnsupported.
func TestResolvePath_ExtractsBinaryToTempdir(t *testing.T) {
	path, err := toolfssearch.ResolvePath()
	vendored := runtime.GOOS == "windows" && runtime.GOARCH == "amd64"
	if !vendored {
		if !errors.Is(err, toolfssearch.ErrUnsupported) {
			t.Fatalf("expected ErrUnsupported on non-vendored platform; got %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("ResolvePath on vendored platform: %v", err)
	}
	if path == "" {
		t.Fatal("expected non-empty path")
	}
	// A second call should return the same memoized path.
	path2, err := toolfssearch.ResolvePath()
	if err != nil || path2 != path {
		t.Fatalf("memoized path drifted: %q vs %q (err=%v)", path, path2, err)
	}
}

// TestRunRipgrep_FakeSpawner_BuildsArgvWithNoConfig pins the
// critical dsh invariant: argv starts with [rgPath, "--no-config"],
// and a non-empty target rides behind a `--` separator. A hostile
// pattern rides as a literal argv element (no shell layer).
//
// The user-controlled argv uses the dsh-parity combined form
// (`--glob=<value>`, `--regexp=<value>`); the test passes a hostile
// pattern through it to verify no transformation happens before rg
// sees it.
func TestRunRipgrep_FakeSpawner_BuildsArgvWithNoConfig(t *testing.T) {
	_, err := toolfssearch.ResolvePath()
	if errors.Is(err, toolfssearch.ErrUnsupported) {
		t.Skip("no vendored binary on this platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	captured := &fakeSpawner{}
	_, _ = toolfssearch.RunRipgrepForTest(
		context.Background(),
		"rg_path_placeholder",
		[]string{"--glob=$(touch pwned)"},
		"some/target",
		toolfssearch.DefaultConfig(),
		"",
		nil,
		captured,
	)
	if captured.calls != 1 {
		t.Fatalf("expected 1 spawn call; got %d", captured.calls)
	}
	if len(captured.argv) < 2 || captured.argv[0] != "rg_path_placeholder" || captured.argv[1] != "--no-config" {
		t.Fatalf("argv[0:2] must be [rgPath, --no-config]; got %v", captured.argv[:2])
	}
	// The hostile pattern rides as a single literal argv element.
	hostileIdx := -1
	for i, a := range captured.argv {
		if a == "--glob=$(touch pwned)" {
			hostileIdx = i
			break
		}
	}
	if hostileIdx < 0 {
		t.Fatalf("argv missing --glob=<hostile>; got %v", captured.argv)
	}
	// The non-empty target rides behind `--`.
	dashIdx := -1
	for i, a := range captured.argv {
		if a == "--" {
			dashIdx = i
			break
		}
	}
	if dashIdx < 0 {
		t.Fatalf("argv missing -- separator before target; got %v", captured.argv)
	}
	if dashIdx+1 >= len(captured.argv) || captured.argv[dashIdx+1] != "some/target" {
		t.Fatalf("argv[%d+1] must be target \"some/target\"; got %v", dashIdx, captured.argv)
	}
}

// TestRunRipgrep_FakeSpawner_NoDoubleDashWhenTargetEmpty pins the
// invariant that no `--` is emitted when the target is empty (rg
// defaults to cwd; injecting an empty `--` confuses its parser).
func TestRunRipgrep_FakeSpawner_NoDoubleDashWhenTargetEmpty(t *testing.T) {
	_, err := toolfssearch.ResolvePath()
	if errors.Is(err, toolfssearch.ErrUnsupported) {
		t.Skip("no vendored binary on this platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	captured := &fakeSpawner{}
	_, _ = toolfssearch.RunRipgrepForTest(
		context.Background(),
		"rg_path_placeholder",
		[]string{"--files", "--glob=*.go"},
		"", // empty target
		toolfssearch.DefaultConfig(),
		"",
		nil,
		captured,
	)
	for _, a := range captured.argv {
		if a == "--" {
			t.Fatalf("argv must not contain -- when target is empty; got %v", captured.argv)
		}
	}
}

// TestClassify_ExitCode0_Success — successful run produces no error.
func TestClassify_ExitCode0_Success(t *testing.T) {
	res := toolfssearch.RunResultFixture(0, "", "", false)
	if clsErr := toolfssearch.ClassifyForTest(res); clsErr != nil {
		t.Fatalf("unexpected error: %v", clsErr)
	}
}

// TestClassify_ExitCode1_ZeroMatches_Success — rg exit 1 means no
// match; still success.
func TestClassify_ExitCode1_ZeroMatches_Success(t *testing.T) {
	res := toolfssearch.RunResultFixture(1, "", "", false)
	if clsErr := toolfssearch.ClassifyForTest(res); clsErr != nil {
		t.Fatalf("unexpected error: %v", clsErr)
	}
}

// TestClassify_ExitCode2_RegexParseError_InvalidPattern — rg emits
// "regex parse error" on stderr when the regex is malformed.
func TestClassify_ExitCode2_RegexParseError_InvalidPattern(t *testing.T) {
	res := toolfssearch.RunResultFixture(2, "regex parse error:\n  foo(\n", "", false)
	clsErr := toolfssearch.ClassifyForTest(res)
	if clsErr == nil {
		t.Fatal("expected error")
	}
	if _, ok := clsErr.(*toolfssearch.SearchError); !ok {
		t.Fatalf("expected *SearchError, got %T", clsErr)
	}
	if !strings.Contains(clsErr.Error(), "SEARCH_INVALID_PATTERN") {
		t.Fatalf("expected SEARCH_INVALID_PATTERN code; got %q", clsErr.Error())
	}
}

// TestClassify_ExitCode2_Other_Failed — non-parse-error rg 2 →
// SEARCH_FAILED.
func TestClassify_ExitCode2_Other_Failed(t *testing.T) {
	res := toolfssearch.RunResultFixture(2, "Permission denied (os error 13)", "", false)
	clsErr := toolfssearch.ClassifyForTest(res)
	if clsErr == nil || !strings.Contains(clsErr.Error(), "SEARCH_FAILED") {
		t.Fatalf("expected SEARCH_FAILED; got %v", clsErr)
	}
}

// TestClassify_SignalKilled_Failed — rg killed by signal.
func TestClassify_SignalKilled_Failed(t *testing.T) {
	res := toolfssearch.RunResultFixture(-1, "", "SIGTERM", false)
	clsErr := toolfssearch.ClassifyForTest(res)
	if clsErr == nil || !strings.Contains(clsErr.Error(), "SEARCH_FAILED") {
		t.Fatalf("expected SEARCH_FAILED on signal; got %v", clsErr)
	}
}

// TestClassify_StdoutLossy_RawOutputOverflow — lossy collection is
// the dsh-verbatim overflow signal.
func TestClassify_StdoutLossy_RawOutputOverflow(t *testing.T) {
	res := toolfssearch.RunResultFixture(0, "", "", true)
	clsErr := toolfssearch.ClassifyForTest(res)
	if clsErr == nil || !strings.Contains(clsErr.Error(), "SEARCH_RAW_OUTPUT_OVERFLOW") {
		t.Fatalf("expected SEARCH_RAW_OUTPUT_OVERFLOW; got %v", clsErr)
	}
}

// TestPreviewLine_MultibyteSafeTruncation: truncation respects UTF-8
// rune boundaries (does not split a multi-byte codepoint).
//
// The algorithm cuts at maxBytes-1 and appends "…". For
// "你好世界hello" (each CJK rune = 3 bytes) with maxBytes=4:
// cut = 3; first rune "你" (3 bytes) fits; second rune "好" (next
// 3 bytes starting at byte 3) does not fit (3+3 > 3); output =
// "你" + "…".
func TestPreviewLine_MultibyteSafeTruncation(t *testing.T) {
	got := toolfssearch.PreviewLine("你好世界hello", 4)
	want := "你" + "…"
	if got != want {
		t.Fatalf("previewLine = %q, want %q", got, want)
	}
}

// TestPreviewLine_Short_NoTruncation: short lines are not truncated.
func TestPreviewLine_Short_NoTruncation(t *testing.T) {
	got := toolfssearch.PreviewLine("hello", 100)
	if got != "hello" {
		t.Fatalf("PreviewLine = %q, want %q", got, "hello")
	}
}

// TestPreviewLine_StripsCRLF: trailing \r\n are removed.
func TestPreviewLine_StripsCRLF(t *testing.T) {
	got := toolfssearch.PreviewLine("hello\r\n", 100)
	if got != "hello" {
		t.Fatalf("PreviewLine = %q, want %q", got, "hello")
	}
}

// TestWorkdirRelative_AbsolutePath: target == workdir → ".".
func TestWorkdirRelative_AbsolutePath(t *testing.T) {
	if got := toolfssearch.WorkdirRelativeForTest("/repo", "/repo"); got != "." {
		t.Fatalf("WorkdirRelative = %q, want %q", got, ".")
	}
}

// TestWorkdirRelative_SubPath: target under workdir → relative path
// (separator-agnostic: the test accepts the OS-native separator).
func TestWorkdirRelative_SubPath(t *testing.T) {
	got := toolfssearch.WorkdirRelativeForTest("/repo/src/foo.go", "/repo")
	wantUnix := "src/foo.go"
	if got != wantUnix && got != filepathFromSlash(wantUnix) {
		t.Fatalf("WorkdirRelative = %q, want %q (or %q)", got, wantUnix, filepathFromSlash(wantUnix))
	}
}

// TestParseGrepMatches_ValidJson: parses the rg --json line shape
// (one match per line).
func TestParseGrepMatches_ValidJson(t *testing.T) {
	raw := []byte(`{"type":"match","data":{"path":{"text":"a.go"},"line_number":3,"lines":{"text":"alpha"}}}
{"type":"begin","data":{"path":{"text":"b.go"}}}
{"type":"match","data":{"path":{"text":"a.go"},"line_number":7,"lines":{"text":"beta"}}}
`)
	matches := toolfssearch.ParseGrepMatchesForTest(raw)
	if len(matches) != 2 {
		t.Fatalf("ParseGrepMatches = %d, want 2", len(matches))
	}
	if matches[0].Path != "a.go" || matches[0].LineNumber != 3 || matches[0].Line != "alpha" {
		t.Fatalf("match[0] = %+v", matches[0])
	}
	if matches[1].LineNumber != 7 || matches[1].Line != "beta" {
		t.Fatalf("match[1] = %+v", matches[1])
	}
}

// TestParseGlobArgs_EmptyPattern_Errors: dsh invariant — pattern
// is required.
func TestParseGlobArgs_EmptyPattern_Errors(t *testing.T) {
	_, err := toolfssearch.ParseGlobArgsForTest(map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "pattern is required") {
		t.Fatalf("expected pattern-required error; got %v", err)
	}
}

// TestParseGlobArgs_HostilePattern_StaysInert: the host pattern
// rides as a literal string; no shell expansion happens here (rg
// handles it natively).
func TestParseGlobArgs_HostilePattern_StaysInert(t *testing.T) {
	in, err := toolfssearch.ParseGlobArgsForTest(map[string]any{
		"pattern": "$(touch pwned)",
		"path":    "--evil",
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if in.Pattern != "$(touch pwned)" {
		t.Fatalf("pattern transformed: %q", in.Pattern)
	}
	if in.Path != "--evil" {
		t.Fatalf("path transformed: %q", in.Path)
	}
}

// TestParseGrepArgs_EmptyPattern_Errors.
func TestParseGrepArgs_EmptyPattern_Errors(t *testing.T) {
	_, err := toolfssearch.ParseGrepArgsForTest(map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "pattern is required") {
		t.Fatalf("expected pattern-required error; got %v", err)
	}
}

// TestResolveConfig_AppliesDefaults: an empty config map produces
// the dsh defaults.
func TestResolveConfig_AppliesDefaults(t *testing.T) {
	c := toolfssearch.ResolveConfigForTest(nil)
	def := toolfssearch.DefaultConfig()
	if !reflect.DeepEqual(c, def) {
		t.Fatalf("nil config should equal defaults;\n  got  %+v\n  want %+v", c, def)
	}
}

// TestResolveConfig_OverridesApply: explicit fields override the
// defaults.
func TestResolveConfig_OverridesApply(t *testing.T) {
	c := toolfssearch.ResolveConfigForTest(map[string]any{
		"globMaxResults":           int64(50),
		"grepMaxMatches":           int64(123),
		"sampleOverCapGlobResults": true,
	})
	if c.GlobMaxResults != 50 {
		t.Fatalf("GlobMaxResults = %d, want 50", c.GlobMaxResults)
	}
	if c.GrepMaxMatches != 123 {
		t.Fatalf("GrepMaxMatches = %d, want 123", c.GrepMaxMatches)
	}
	if !c.SampleOverCapGlobResults {
		t.Fatal("SampleOverCapGlobResults = false, want true")
	}
}

// TestValidateConfig_RejectsInvertedGrace: graceMs > MaxTimerDelayMs
// fails the plugin.
func TestValidateConfig_RejectsInvertedGrace(t *testing.T) {
	c := toolfssearch.DefaultConfig()
	c.GraceMs = toolfssearch.MaxTimerDelayMs + 1
	if err := toolfssearch.ValidateConfigForTest(c); err == nil {
		t.Fatal("expected inverted-grace error")
	}
}

// TestValidateConfig_RejectsZero: any zero field is rejected.
func TestValidateConfig_RejectsZero(t *testing.T) {
	c := toolfssearch.DefaultConfig()
	c.GlobMaxResults = 0
	if err := toolfssearch.ValidateConfigForTest(c); err == nil {
		t.Fatal("expected zero-globMaxResults error")
	}
}

// TestPlugin_AppliesAndRegisters: cordis wiring end-to-end.
func TestPlugin_AppliesAndRegisters(t *testing.T) {
	if _, err := toolfssearch.ResolvePath(); errors.Is(err, toolfssearch.ErrUnsupported) {
		t.Skip("no vendored binary on this platform")
	}
	ctx := bootSearchCtx(t)
	if _, err := ctx.Plugin(toolfssearch.Plugin(), nil); err != nil {
		t.Fatalf("Plugin: %v", err)
	}
}

// --- helpers ---

// fakeSpawner captures Spawn invocations so the test can assert the
// argv vector without actually executing ripgrep.
type fakeSpawner struct {
	calls int
	argv  []string
	cwd   string
	cfg   toolfssearch.Config
}

func (f *fakeSpawner) Spawn(_ context.Context, _ string, argv []string, cwd string, cfg toolfssearch.Config, _ context.Context) (toolfssearch.RunResult, error) {
	f.calls++
	f.argv = append([]string(nil), argv...)
	f.cwd = cwd
	f.cfg = cfg
	src := toolfssearch.RunResultFixture(0, "", "", false)
	return toolfssearch.RunResultFromLike(src), nil
}
