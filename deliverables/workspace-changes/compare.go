package workspacechanges

import (
	"strings"
	"time"
)

// contextLines is the unified-diff context around each change (dsh
// CONTEXT_LINES, jsdiff structuredPatch context).
const contextLines = 3

// maxEditDistance bounds the Myers search on top of the time budget: a
// comparison needing more edits degrades to whole-file replacement, which
// keeps the backtracking trace's memory bounded.
const maxEditDistance = 20_000

// Hunk is one unified-diff hunk with three context lines; every line keeps
// its `+`, `-`, or space prefix (dsh WorkspaceDiffHunk).
type Hunk struct {
	OldStart int      `json:"oldStart"`
	OldLines int      `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines int      `json:"newLines"`
	Lines    []string `json:"lines"`
}

// comparison is a line comparison's hunks, whether the time budget degraded
// them, and the changed-line totals they carry (dsh Comparison).
type comparison struct {
	hunks   []Hunk
	coarse  bool
	added   int
	deleted int
}

// textLines are the content lines of one side: a nil side (absent file) and
// empty text are zero lines, and a missing final newline does not add a line
// (dsh terminated + lines).
func textLines(text *string) []string {
	if text == nil || *text == "" {
		return nil
	}
	t := strings.TrimSuffix(*text, "\n")
	return strings.Split(t, "\n")
}

// compareText compares two texts line by line (dsh compareText). A nil side
// means the file did not exist. A comparison that exceeds timeout yields one
// hunk deleting every old line and adding every new line.
func compareText(before, after *string, timeout time.Duration) comparison {
	a, b := textLines(before), textLines(after)
	comps, ok := diffComponents(a, b, time.Now().Add(timeout))
	var c comparison
	if !ok {
		c.coarse = true
		lines := make([]string, 0, len(a)+len(b))
		for _, l := range a {
			lines = append(lines, "-"+l)
		}
		for _, l := range b {
			lines = append(lines, "+"+l)
		}
		c.hunks = []Hunk{{OldStart: 1, OldLines: len(a), NewStart: 1, NewLines: len(b), Lines: lines}}
	} else {
		c.hunks = hunksOf(comps)
	}
	if c.hunks == nil {
		c.hunks = []Hunk{}
	}
	for _, h := range c.hunks {
		for _, l := range h.Lines {
			switch {
			case strings.HasPrefix(l, "+"):
				c.added++
			case strings.HasPrefix(l, "-"):
				c.deleted++
			}
		}
	}
	return c
}

// component is a run of equal, removed, or added lines (jsdiff change
// object).
type component struct {
	kind  byte // ' ' equal, '-' removed, '+' added
	lines []string
}

// diffComponents is a Myers line diff. Within each change region removed
// lines precede added lines, as jsdiff reports them. It returns ok=false
// when the deadline or the edit-distance cap is exceeded.
func diffComponents(a, b []string, deadline time.Time) ([]component, bool) {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	ops, ok := myers(ma, mb, deadline)
	if !ok {
		return nil, false
	}
	var comps []component
	push := func(kind byte, line string) {
		if n := len(comps); n > 0 && comps[n-1].kind == kind {
			comps[n-1].lines = append(comps[n-1].lines, line)
			return
		}
		comps = append(comps, component{kind: kind, lines: []string{line}})
	}
	for _, l := range a[:pre] {
		push(' ', l)
	}
	// Reorder each change region: removals first, then additions.
	var dels, adds []string
	flush := func() {
		for _, l := range dels {
			push('-', l)
		}
		for _, l := range adds {
			push('+', l)
		}
		dels, adds = nil, nil
	}
	ai, bi := 0, 0
	for _, op := range ops {
		switch op {
		case ' ':
			flush()
			push(' ', ma[ai])
			ai++
			bi++
		case '-':
			dels = append(dels, ma[ai])
			ai++
		case '+':
			adds = append(adds, mb[bi])
			bi++
		}
	}
	flush()
	for _, l := range a[len(a)-suf:] {
		push(' ', l)
	}
	return comps, true
}

// myers returns the edit script (' ', '-', '+') turning a into b.
func myers(a, b []string, deadline time.Time) ([]byte, bool) {
	n, m := len(a), len(b)
	if n == 0 || m == 0 {
		ops := make([]byte, 0, n+m)
		for range a {
			ops = append(ops, '-')
		}
		for range b {
			ops = append(ops, '+')
		}
		return ops, true
	}
	maxD := n + m
	if maxD > maxEditDistance {
		maxD = maxEditDistance
	}
	offset := maxD + 1
	v := make([]int, 2*maxD+3)
	var trace [][]int
	for d := 0; d <= maxD; d++ {
		if d%64 == 0 && time.Now().After(deadline) {
			return nil, false
		}
		snapshot := make([]int, 2*d+3)
		copy(snapshot, v[offset-d-1:offset+d+2])
		trace = append(trace, snapshot)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				return backtrack(trace, a, b, d), true
			}
		}
	}
	return nil, false
}

// backtrack walks the saved frontiers back from (n, m) to (0, 0).
func backtrack(trace [][]int, a, b []string, dEnd int) []byte {
	x, y := len(a), len(b)
	var rev []byte
	for d := dEnd; d > 0; d-- {
		vPrev := trace[d] // frontier before step d, indexed k+d+1
		at := func(k int) int { return vPrev[k+d+1] }
		k := x - y
		var prevK int
		if k == -d || (k != d && at(k-1) < at(k+1)) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := at(prevK)
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			rev = append(rev, ' ')
			x--
			y--
		}
		if x == prevX {
			rev = append(rev, '+')
			y--
		} else {
			rev = append(rev, '-')
			x--
		}
	}
	for x > 0 && y > 0 {
		rev = append(rev, ' ')
		x--
		y--
	}
	ops := make([]byte, len(rev))
	for i, op := range rev {
		ops[len(rev)-1-i] = op
	}
	return ops
}

// hunksOf builds unified-diff hunks from change components exactly as
// jsdiff structuredPatch does (context 3; hunks within 2*context equal
// lines are joined).
func hunksOf(diff []component) []Hunk {
	diff = append(diff, component{kind: ' '}) // sentinel, as jsdiff appends
	var hunks []Hunk
	oldRangeStart, newRangeStart := 0, 0
	var cur []string
	oldLine, newLine := 1, 1
	ctx := func(lines []string) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = " " + l
		}
		return out
	}
	for i, c := range diff {
		if c.kind != ' ' {
			if oldRangeStart == 0 {
				oldRangeStart, newRangeStart = oldLine, newLine
				if i > 0 {
					prev := diff[i-1].lines
					if len(prev) > contextLines {
						prev = prev[len(prev)-contextLines:]
					}
					cur = ctx(prev)
					oldRangeStart -= len(cur)
					newRangeStart -= len(cur)
				}
			}
			for _, l := range c.lines {
				cur = append(cur, string(c.kind)+l)
			}
			if c.kind == '+' {
				newLine += len(c.lines)
			} else {
				oldLine += len(c.lines)
			}
			continue
		}
		if oldRangeStart != 0 {
			if len(c.lines) <= contextLines*2 && i < len(diff)-2 {
				cur = append(cur, ctx(c.lines)...)
			} else {
				size := min(len(c.lines), contextLines)
				cur = append(cur, ctx(c.lines[:size])...)
				hunks = append(hunks, Hunk{
					OldStart: oldRangeStart,
					OldLines: oldLine - oldRangeStart + size,
					NewStart: newRangeStart,
					NewLines: newLine - newRangeStart + size,
					Lines:    cur,
				})
				oldRangeStart, newRangeStart = 0, 0
				cur = nil
			}
		}
		oldLine += len(c.lines)
		newLine += len(c.lines)
	}
	return hunks
}
