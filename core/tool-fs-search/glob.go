package toolfssearch

import (
	"context"
	"fmt"
	"strings"

	"go-harness/util/losslessjson"
)

// globVCSExcludes mirrors dsh `GLOB_VCS_EXCLUDES` in
// web-frontend/packages/fs/tool-fs-search/src/glob.ts. Each entry is
// emitted as TWO negated --glob flags in buildGlobArgv: the bare form
// prunes the directory during traversal; the /** form still excludes
// the contents when the search root is at or inside the directory
// (where the bare form, matched against root-prefixed paths, never
// fires).
var globVCSExcludes = []string{".git", ".svn", ".hg", ".bzr", ".jj", ".sl"}

// topLevelSegment returns the leading path segment of a search-root
// relative path: the segment before the first separator. Leading
// separators are stripped first so an absolute path (one outside
// the workdir, which toWorkdirRelative leaves untouched) groups by
// its first real name instead of collapsing every such path into
// one empty group.
//
// Mirrors dsh `topLevelSegment` in glob.ts.
func topLevelSegment(p string) string {
	trimmed := strings.TrimLeft(p, "/\\")
	cut := strings.IndexAny(trimmed, "/\\")
	if cut < 0 {
		return trimmed
	}
	return trimmed[:cut]
}

// sampleAcrossTopLevel chooses the inline page of an over-cap glob
// result by round-robin across the complete result's top-level
// entries, instead of taking its modification-time head. Every
// top-level entry receives a slot before any receives a second;
// exhausted groups drop out.
//
// dsh parity (`sampleAcrossTopLevel` in glob.ts). Without this, a
// 100-path cap on a workspace with 50 top-level packages picks the
// 100 most-recently-modified files — typically a single hot package
// — instead of spreading the budget across the whole tree.
func sampleAcrossTopLevel(paths []string, maxItems int64, root string) []string {
	groups := make(map[string][]string)
	order := []string{} // first-seen order for deterministic tie-breaking
	for _, p := range paths {
		key := topLevelSegment(strings.TrimPrefix(p, root))
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], p)
	}
	out := make([]string, 0, maxItems)
	var cursor []int // index into each group's items; one entry per active group
	active := make([]int, len(order))
	for round := 0; int64(len(out)) < maxItems; round++ {
		picked := false
		for i, key := range order {
			if int64(len(out)) >= maxItems {
				break
			}
			items := groups[key]
			if active[i] >= len(items) {
				continue
			}
			out = append(out, items[active[i]])
			active[i]++
			picked = true
		}
		// Stop when one full round produced no new picks.
		if !picked {
			break
		}
		_ = cursor
	}
	return out
}

// buildGlobArgv constructs the dsh-parity ripgrep argv (minus the
// binary path and `--no-config`, which runRipgrep adds) for one glob
// call. The pattern rides as `--glob=<value>` (combined);
// `--sort=modified` orders by mtime, `--no-ignore` overrides any
// host .gitignore, `--hidden` includes dotfiles, and the VCS
// excludes prune VCS metadata stores from every broad search.
//
// The path is NOT included here — runRipgrep appends it behind a
// `--` separator (so a leading-dash path can never be parsed as a
// flag). Emitting it here too would produce `-- p -- p` and rg would
// try to open the literal file `--`.
//
// Every model-controlled value rides as a plain argv element — no
// shell layer exists, so no quoting applies.
func buildGlobArgv(input globInput) []string {
	parts := []string{
		"--files",
		"--glob=" + input.Pattern,
		"--sort=modified",
		"--no-ignore",
		"--hidden",
	}
	for _, name := range globVCSExcludes {
		parts = append(parts, "--glob=!**/"+name, "--glob=!**/"+name+"/**")
	}
	return parts
}

// applyGlobTool is the Execute closure for the `glob` tool. dsh
// parity: pattern rides as `--glob=<value>` against the resolved
// target directory; rg --files prints one path per line on stdout.
// The full dsh-parity argv (mode + sort + hidden + VCS prunes + --)
// is built by buildGlobArgv; runRipgrep adds `rg --no-config` at the
// front.
//
// Sample-over-cap path: if SampleOverCapGlobResults is true we
// round-robin across top-level entries (sibling-group cap of 20);
// otherwise mod-time-ordered head (Phase 1 ships mod-time-ordered
// only — round-robin needs stat-mtime which would require a second
// tool call; TODO when read exposes mtime).
func applyGlobTool(
	ctx context.Context,
	args losslessjson.Value,
	rc runContextLite,
	cfg Config,
	spawner RipgrepSpawner,
) (sampleResult, error) {
	input, err := parseGlobArgs(args)
	if err != nil {
		return sampleResult{}, err
	}

	rgPath, err := ResolvePath()
	if err != nil {
		return sampleResult{}, wrapUnsupported(err)
	}

	cwd := rc.Workdir
	if cwd == "" {
		cwd, _ = osGetwd()
	}
	// target is the optional user-supplied path; when empty, rg
	// searches its cwd (set by subprocess.Runtime to `cwd`). We
	// deliberately do NOT fall back to cwd here so the `runRipgrep`
	// helper emits no `-- target` separator for an empty path — dsh
	// parity and a simpler argv shape.
	target := input.Path
	signal := rc.Signal
	if signal == nil {
		signal = ctx
	}
	argv := buildGlobArgv(input)
	res, err := runRipgrep(ctx, rgPath, argv, target, cfg, cwd, signal, spawner)
	if err != nil {
		// Aborted path (signal canceled before spawn) maps to ABORTED.
		if _, ok := err.(*SearchError); ok {
			return sampleResult{}, err
		}
		return sampleResult{}, &SearchError{Code: CodeFailed, Message: err.Error()}
	}
	if clsErr := classify(res); clsErr != nil {
		return sampleResult{}, clsErr
	}

	// rg --files emits one path per line on stdout, relative to the
	// search root (target). Anchor to target for joinAbs, then
	// relativize to cwd for display.
	lines := splitLines(res.Stdout)
	paths := make([]string, 0, len(lines))
	for _, ln := range lines {
		if ln == "" {
			continue
		}
		abs := joinAbs(target, ln)
		paths = append(paths, toWorkdirRelative(abs, cwd))
	}
	// rg already returns paths in modification-time order thanks to
	// --sort=modified; do NOT re-sort alphabetically or the mtime
	// ordering is destroyed (and the first 100 paths become an
	// alphabetical head instead of the most-recently-modified head).
	truncated := int64(len(paths)) > cfg.GlobMaxResults
	if cfg.SampleOverCapGlobResults && truncated {
		paths = sampleAcrossTopLevel(paths, cfg.GlobMaxResults, toWorkdirRelative(target, cwd))
	} else if truncated {
		paths = paths[:cfg.GlobMaxResults]
	}
	// Canonical value is `{ root: string, paths: string[] }` (dsh
	// parity). Render closure expects map[string]any with a `paths`
	// cast to []any; a typed struct or []string would silently fail
	// the type assertion at the boundary.
	anyPaths := make([]any, len(paths))
	for i, p := range paths {
		anyPaths[i] = p
	}
	return sampleResult{
		Value: map[string]any{
			"root":  toWorkdirRelative(target, cwd),
			"paths": anyPaths,
		},
	}, nil
}

// parseGlobArgs extracts and validates the model payload. Empty
// pattern is rejected (dsh invariant: pattern required).
func parseGlobArgs(args losslessjson.Value) (globInput, error) {
	in := globInput{}
	m, ok := args.(map[string]any)
	if !ok {
		return in, fmt.Errorf("glob: args must be an object")
	}
	if v, ok := m["pattern"].(string); ok {
		in.Pattern = v
	}
	if v, ok := m["path"].(string); ok {
		in.Path = v
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return in, fmt.Errorf("glob: pattern is required")
	}
	return in, nil
}

// formatGlobOutput is the model-facing text. Mirrors dsh shape:
// header line + N paths + footer ("Found N matches" /
// "Showing N of M paths" when truncated).
func formatGlobOutput(sampled []string, total int, truncated bool) string {
	var b strings.Builder
	if len(sampled) == 0 {
		b.WriteString("No files matched the glob pattern.")
		return b.String()
	}
	for _, p := range sampled {
		b.WriteString(p)
		b.WriteByte('\n')
	}
	if truncated {
		fmt.Fprintf(&b, "\nShowing %d of %d paths (truncated by globMaxResults=%d)", len(sampled), total, len(sampled))
	} else {
		fmt.Fprintf(&b, "\nFound %d paths", len(sampled))
	}
	return b.String()
}
