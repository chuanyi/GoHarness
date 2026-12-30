// Tests for the over-cap sampling strategy. The two modes dsh
// supports are pinned here:
//   - sampleOverCapGlobResults=false → modification-time-ordered head
//     (rg already returns this order thanks to --sort=modified)
//   - sampleOverCapGlobResults=true  → round-robin across top-level
//     entries (every entry gets one slot before any gets a second)
package toolfssearch_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	toolfssearch "go-harness/core/tool-fs-search"
)

// TestSampleAcrossTopLevel_RoundRobinAcrossEntries verifies the core
// invariant: with 4 top-level entries and a cap of 4, every entry
// gets exactly one slot before any entry gets a second.
func TestSampleAcrossTopLevel_RoundRobinAcrossEntries(t *testing.T) {
	paths := []string{
		"a/x.go",
		"a/y.go",
		"b/x.go",
		"b/y.go",
		"c/x.go",
		"c/y.go",
		"d/x.go",
		"d/y.go",
	}
	got := toolfssearch.SampleAcrossTopLevelForTest(paths, 4, ".")
	want := []string{"a/x.go", "b/x.go", "c/x.go", "d/x.go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SampleAcrossTopLevel = %v, want %v", got, want)
	}
}

// TestSampleAcrossTopLevel_ExhaustsAfterGroupsDrained verifies that
// when groups have different sizes, the sampler continues to rotate
// through the still-active groups and stops cleanly when every
// group is drained (no panic, no infinite loop).
func TestSampleAcrossTopLevel_ExhaustsAfterGroupsDrained(t *testing.T) {
	paths := []string{
		"a/1.go",
		"a/2.go",
		"a/3.go",
		"b/1.go",
		"c/1.go",
		"c/2.go",
	}
	// 6 paths over 3 groups; cap 10 must yield all 6 (no padding).
	got := toolfssearch.SampleAcrossTopLevelForTest(paths, 10, ".")
	want := []string{"a/1.go", "b/1.go", "c/1.go", "a/2.go", "c/2.go", "a/3.go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SampleAcrossTopLevel = %v, want %v", got, want)
	}
}

// TestSampleAcrossTopLevel_NoInfiniteLoopOnZeroCap guards against
// the obvious off-by-one: a cap of 0 must return an empty slice
// immediately, not enter the round loop forever.
func TestSampleAcrossTopLevel_NoInfiniteLoopOnZeroCap(t *testing.T) {
	paths := []string{"a.go", "b.go"}
	got := toolfssearch.SampleAcrossTopLevelForTest(paths, 0, ".")
	if len(got) != 0 {
		t.Errorf("SampleAcrossTopLevel(0 cap) = %v, want []", got)
	}
}

// TestSampleAcrossTopLevel_FirstSeenOrderDeterministic verifies
// that across multiple calls with the same input, the sampler
// returns the same output, and that first-seen order matches
// input order.
func TestSampleAcrossTopLevel_FirstSeenOrderDeterministic(t *testing.T) {
	paths := []string{
		"zeta/x.go", "zeta/y.go",
		"alpha/x.go", "alpha/y.go",
		"mu/x.go", "mu/y.go",
	}
	first := toolfssearch.SampleAcrossTopLevelForTest(paths, 3, ".")
	second := toolfssearch.SampleAcrossTopLevelForTest(paths, 3, ".")
	if !reflect.DeepEqual(first, second) {
		t.Errorf("non-deterministic: first=%v second=%v", first, second)
	}
	// First-seen order must match input order: zeta, alpha, mu.
	want := []string{"zeta/x.go", "alpha/x.go", "mu/x.go"}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("first-seen order = %v, want %v", first, want)
	}
}

// TestSampleAcrossTopLevel_BoundedByCap: any cap > 0 with at least
// that many paths yields exactly cap items (no more).
func TestSampleAcrossTopLevel_BoundedByCap(t *testing.T) {
	paths := make([]string, 50)
	for i := range paths {
		paths[i] = "p/x.go"
	}
	got := toolfssearch.SampleAcrossTopLevelForTest(paths, 7, ".")
	if int64(len(got)) != 7 {
		t.Errorf("len = %d, want 7", len(got))
	}
}

// TestApplyGlobTool_SamplingMode_SpansTree exercises the
// end-to-end behavior: with SampleOverCapGlobResults=true, the
// inline page must contain entries from at least 4 different
// top-level groups (not concentrated in one hot package).
func TestApplyGlobTool_SamplingMode_SpansTree(t *testing.T) {
	skipIfNoVendoredRg(t)
	stdoutRecorder := &stdoutInjectingSpawner{stdout: strings.Join([]string{
		"a/f0.go", "a/f1.go", "a/f2.go", "a/f3.go",
		"b/f0.go", "b/f1.go", "b/f2.go", "b/f3.go",
		"c/f0.go", "c/f1.go", "c/f2.go", "c/f3.go",
		"d/f0.go", "d/f1.go", "d/f2.go", "d/f3.go",
		"e/f0.go", "e/f1.go", "e/f2.go", "e/f3.go",
	}, "\n") + "\n"}
	cfg := toolfssearch.DefaultConfig()
	cfg.SampleOverCapGlobResults = true
	cfg.GlobMaxResults = 8
	res, err := toolfssearch.ApplyGlobToolForTest(
		t.Context(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(),
		nil,
		cfg,
		stdoutRecorder,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	m := res.Value.(map[string]any)
	rawPaths := m["paths"].([]any)
	if len(rawPaths) != 8 {
		t.Fatalf("paths len = %d, want 8", len(rawPaths))
	}
	groupsSeen := map[string]bool{}
	for _, p := range rawPaths {
		groupsSeen[p.(string)[0:1]] = true
	}
	if len(groupsSeen) < 4 {
		t.Errorf("sampling must span >=4 groups, only saw %v (full: %v)", groupsSeen, rawPaths)
	}
}

// TestApplyGlobTool_HeadMode_FirstN verifies the default (off)
// mode: cap returns the FIRST N paths from rg's mtime order,
// which equals the most-recently-modified head.
func TestApplyGlobTool_HeadMode_FirstN(t *testing.T) {
	skipIfNoVendoredRg(t)
	stdoutRecorder := &stdoutInjectingSpawner{stdout: strings.Join([]string{
		"hot/f0.go",
		"hot/f1.go",
		"cold/f0.go",
		"cold/f1.go",
		"old/f0.go",
	}, "\n") + "\n"}
	cfg := toolfssearch.DefaultConfig()
	cfg.SampleOverCapGlobResults = false
	cfg.GlobMaxResults = 3
	res, err := toolfssearch.ApplyGlobToolForTest(
		t.Context(),
		map[string]any{"pattern": "*.go"},
		t.TempDir(),
		nil,
		cfg,
		stdoutRecorder,
	)
	if err != nil {
		t.Fatalf("applyGlobTool: %v", err)
	}
	m := res.Value.(map[string]any)
	rawPaths := m["paths"].([]any)
	want := []any{"hot/f0.go", "hot/f1.go", "cold/f0.go"}
	if !reflect.DeepEqual(rawPaths, want) {
		t.Errorf("head mode = %v, want %v", rawPaths, want)
	}
}

// stdoutInjectingSpawner is a fake RipgrepSpawner that returns the
// caller-supplied stdout as if rg had emitted it. The exit code is
// 0 (success-with-results).
type stdoutInjectingSpawner struct {
	stdout string
}

func (s *stdoutInjectingSpawner) Spawn(_ context.Context, _ string, _ []string, _ string, _ toolfssearch.Config, _ context.Context) (toolfssearch.RunResult, error) {
	src := toolfssearch.RunResultFixture(0, "", "", false)
	res := toolfssearch.RunResultFromLike(src)
	res.Stdout = []byte(s.stdout)
	return res, nil
}
