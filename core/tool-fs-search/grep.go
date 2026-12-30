package toolfssearch

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"go-harness/util/losslessjson"
)

// applyGrepTool is the Execute closure for the `grep` tool. dsh
// parity: pattern rides as `--regexp=<value>`; include rides as
// `--glob=<value>` (one positive glob; brace alternation accepted);
// the path rides behind `--` (added by runRipgrep) so a leading-dash
// path can never be parsed as a flag. rg --json emits
// line-delimited records; we parse the `match` records only.
func applyGrepTool(
	ctx context.Context,
	args losslessjson.Value,
	rc runContextLite,
	cfg Config,
	spawner RipgrepSpawner,
) (sampleResult, error) {
	input, err := parseGrepArgs(args)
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
	// searches its cwd (set by subprocess.Runtime to `cwd`). dsh
	// parity: no `-- target` separator is emitted for an empty path.
	target := input.Path
	signal := rc.Signal
	if signal == nil {
		signal = ctx
	}
	argv := []string{
		"--json",
		"--regexp=" + input.Pattern,
	}
	if input.Include != "" {
		argv = append(argv, "--glob="+input.Include)
	}
	res, err := runRipgrep(ctx, rgPath, argv, target, cfg, cwd, signal, spawner)
	if err != nil {
		if _, ok := err.(*SearchError); ok {
			return sampleResult{}, err
		}
		return sampleResult{}, &SearchError{Code: CodeFailed, Message: err.Error()}
	}
	if clsErr := classify(res); clsErr != nil {
		return sampleResult{}, clsErr
	}

	matches := parseGrepMatches(res.Stdout)
	// Truncate per match cap.
	if int64(len(matches)) > cfg.GrepMaxMatches {
		matches = matches[:cfg.GrepMaxMatches]
	}
	// Make paths workdir-relative for display; apply per-line
	// preview-byte cap.
	for i := range matches {
		abs := joinAbs(target, matches[i].Path)
		matches[i].Path = toWorkdirRelative(abs, cwd)
		matches[i].Line = previewLine(matches[i].Line, int(cfg.GrepMaxLineBytes))
	}
	// Sort: by path asc, then by lineNumber asc (matches dsh
	// sort-stable behavior).
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Path != matches[j].Path {
			return matches[i].Path < matches[j].Path
		}
		return matches[i].LineNumber < matches[j].LineNumber
	})
	// Canonical value is `{ matches: GrepMatch[] }` (dsh parity).
	// map[string]any is required: the Render closure expects it
	// (a typed struct would silently fail the type assertion), and
	// each match must also be map[string]any (typed GrepMatch
	// would fail `match.(map[string]any)` at the same boundary).
	anyMatches := make([]any, len(matches))
	for i, m := range matches {
		anyMatches[i] = map[string]any{
			"path":       m.Path,
			"lineNumber": m.LineNumber,
			"line":       m.Line,
		}
	}
	return sampleResult{
		Value: map[string]any{
			"matches": anyMatches,
		},
	}, nil
}

// parseGrepArgs extracts and validates the model payload.
// Whitespace-only pattern is allowed (dsh: matches non-empty string).
// include: optional; brace expansion accepted (rg handles natively).
func parseGrepArgs(args losslessjson.Value) (grepInput, error) {
	in := grepInput{}
	m, ok := args.(map[string]any)
	if !ok {
		return in, fmt.Errorf("grep: args must be an object")
	}
	if v, ok := m["pattern"].(string); ok {
		in.Pattern = v
	}
	if v, ok := m["path"].(string); ok {
		in.Path = v
	}
	if v, ok := m["include"].(string); ok {
		in.Include = v
	}
	if in.Pattern == "" {
		return in, fmt.Errorf("grep: pattern is required")
	}
	return in, nil
}

// formatGrepMatches renders matched lines as `path:line:lineText`,
// grouped by file with a header per group. dsh parity.
func formatGrepMatches(matches []GrepMatch, truncated bool, total int) string {
	if len(matches) == 0 {
		return "No matches."
	}
	var b strings.Builder
	current := ""
	for _, m := range matches {
		if m.Path != current {
			if current != "" {
				b.WriteByte('\n')
			}
			b.WriteString(m.Path)
			b.WriteByte('\n')
			current = m.Path
		}
		fmt.Fprintf(&b, "  %d:%s\n", m.LineNumber, m.Line)
	}
	if truncated {
		fmt.Fprintf(&b, "\nShowing %d of %d matches (truncated by grepMaxMatches)", len(matches), total)
	} else {
		fmt.Fprintf(&b, "\n%d matches", len(matches))
	}
	return b.String()
}
