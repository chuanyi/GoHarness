package toolfssearch

// Test-helper exports. These exist solely so the _test package can
// probe the runtime seam without instantiating the live subprocess
// runtime. They are package-internal but exported to satisfy the
// cross-package _test boundary (Go's external test package cannot
// see unexported names).
//
// DO NOT use these from production code; they will be removed when
// the test suite is migrated to internal/.

import (
	"context"
	"errors"

	"go-harness/util/losslessjson"
)

// runResultLike is a test-only mirror of runResult with the same
// field shape so the classify helper can be unit-tested without
// constructing a real rg subprocess.
type runResultLike struct {
	ExitCode    *int
	Signal      string
	Stderr      []byte
	StdoutLossy bool
}

// ClassifyForTest mirrors the package-private classify() for tests.
func ClassifyForTest(r runResultLike) error {
	res := runResult{
		ExitCode:    r.ExitCode,
		Signal:      r.Signal,
		Stderr:      r.Stderr,
		StdoutLossy: r.StdoutLossy,
	}
	return errFromClassify(classify(res))
}

// RunResultFixture builds a runResultLike for tests. exitCode < 0
// is treated as "no exit code" (signal-driven path).
func RunResultFixture(exitCode int, stderr string, signal string, lossy bool) runResultLike {
	r := runResultLike{
		Signal:      signal,
		Stderr:      []byte(stderr),
		StdoutLossy: lossy,
	}
	if exitCode >= 0 {
		ec := exitCode
		r.ExitCode = &ec
	}
	return r
}

// RunResult mirrors runResult for the spawner interface —
// production callers use the package-private type; the _test package
// uses this name via the package export.
type RunResult = runResult

// RunResultFromLike converts a runResultLike (test fixture) into the
// internal runResult so test fakes satisfy the RipgrepSpawner
// interface without exposing the internal type to test code.
func RunResultFromLike(s runResultLike) RunResult {
	return RunResult{
		ExitCode:    s.ExitCode,
		Signal:      s.Signal,
		Stderr:      s.Stderr,
		StdoutLossy: s.StdoutLossy,
	}
}

func errFromClassify(e *SearchError) error {
	if e == nil {
		return nil
	}
	return e
}

// RunRipgrepForTest exposes the package-private runRipgrep helper so
// the _test package can drive a fake spawner.
func RunRipgrepForTest(
	ctx context.Context,
	rgPath string,
	argvExtra []string,
	target string,
	cfg Config,
	cwd string,
	signal context.Context,
	spawner RipgrepSpawner,
) (runResult, error) {
	return runRipgrep(ctx, rgPath, argvExtra, target, cfg, cwd, signal, spawner)
}

// ResolveConfigForTest exposes resolveConfig.
func ResolveConfigForTest(cfg any) Config { return resolveConfig(cfg) }

// ValidateConfigForTest exposes validateConfig.
func ValidateConfigForTest(c Config) error { return validateConfig(c) }

// ParseGrepMatchesForTest exposes parseGrepMatches.
func ParseGrepMatchesForTest(raw []byte) []GrepMatch { return parseGrepMatches(raw) }

// ParseGlobArgsForTest exposes parseGlobArgs.
func ParseGlobArgsForTest(args map[string]any) (globInput, error) {
	return parseGlobArgs(args)
}

// ParseGrepArgsForTest exposes parseGrepArgs.
func ParseGrepArgsForTest(args map[string]any) (grepInput, error) {
	return parseGrepArgs(args)
}

// SampleAcrossTopLevelForTest exposes sampleAcrossTopLevel so the
// _test package can pin the round-robin behavior.
func SampleAcrossTopLevelForTest(paths []string, maxItems int64, root string) []string {
	return sampleAcrossTopLevel(paths, maxItems, root)
}

// ApplyGlobToolForTest exposes applyGlobTool so the _test package can
// drive a fake spawner or the live one without booting the plugin
// (which would re-register the tool globally). Production callers
// reach applyGlobTool through the registered tool's Execute closure.
func ApplyGlobToolForTest(
	ctx context.Context,
	args losslessjson.Value,
	workdir string,
	signal context.Context,
	cfg Config,
	spawner RipgrepSpawner,
) (sampleResult, error) {
	return applyGlobTool(ctx, args, runContextLite{Workdir: workdir, Signal: signal}, cfg, spawner)
}

// ApplyGrepToolForTest mirrors ApplyGlobToolForTest for grep.
func ApplyGrepToolForTest(
	ctx context.Context,
	args losslessjson.Value,
	workdir string,
	signal context.Context,
	cfg Config,
	spawner RipgrepSpawner,
) (sampleResult, error) {
	return applyGrepTool(ctx, args, runContextLite{Workdir: workdir, Signal: signal}, cfg, spawner)
}

// PreviewLine exposes previewLine.
func PreviewLine(s string, maxBytes int) string { return previewLine(s, maxBytes) }

// WorkdirRelativeForTest exposes toWorkdirRelative.
func WorkdirRelativeForTest(target, workdir string) string {
	return toWorkdirRelative(target, workdir)
}

// Unused-import guard so `errors` is referenced when no path needs it.
var _ = errors.New
