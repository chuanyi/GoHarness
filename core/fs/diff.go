package fs

import "strings"

// diffContext is the unchanged-line context kept around each hunk (dsh
// tool-fs DIFF_CONTEXT, jsdiff structuredPatch context).
const diffContext = 3

// diffMaxCells bounds the LCS table for the changed middle of a diff; a
// larger middle is reported as one whole replacement hunk.
const diffMaxCells = 4_000_000

// FileDiff is one hunk of a file change (dsh FileDiff): the hunk's old
// lines (nil when it only adds) and new lines, context included.
type FileDiff struct {
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText string  `json:"newText"`
}

// splitDiffLines splits text jsdiff-style: each line keeps its "\n", so a
// change to the final newline shows as a changed last line.
func splitDiffLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

type diffOp struct {
	kind byte // ' ' equal, '-' delete, '+' insert
	line string
}

// diffLines returns the line edit script turning a into b: a common
// prefix / suffix, and an LCS over the middle.
func diffLines(a, b []string) []diffOp {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ops := make([]diffOp, 0, len(a)+len(b))
	for _, l := range a[:pre] {
		ops = append(ops, diffOp{' ', l})
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	switch {
	case len(ma) == 0 || len(mb) == 0 || len(ma)*len(mb) > diffMaxCells:
		for _, l := range ma {
			ops = append(ops, diffOp{'-', l})
		}
		for _, l := range mb {
			ops = append(ops, diffOp{'+', l})
		}
	default:
		n, m := len(ma), len(mb)
		// lcs[i][j] = LCS length of ma[i:], mb[j:].
		lcs := make([][]int32, n+1)
		for i := range lcs {
			lcs[i] = make([]int32, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if ma[i] == mb[j] {
					lcs[i][j] = lcs[i+1][j+1] + 1
				} else if lcs[i+1][j] >= lcs[i][j+1] {
					lcs[i][j] = lcs[i+1][j]
				} else {
					lcs[i][j] = lcs[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < n && j < m {
			switch {
			case ma[i] == mb[j]:
				ops = append(ops, diffOp{' ', ma[i]})
				i++
				j++
			case lcs[i+1][j] >= lcs[i][j+1]:
				ops = append(ops, diffOp{'-', ma[i]})
				i++
			default:
				ops = append(ops, diffOp{'+', mb[j]})
				j++
			}
		}
		for ; i < n; i++ {
			ops = append(ops, diffOp{'-', ma[i]})
		}
		for ; j < m; j++ {
			ops = append(ops, diffOp{'+', mb[j]})
		}
	}
	for _, l := range a[len(a)-suf:] {
		ops = append(ops, diffOp{' ', l})
	}
	return ops
}

// ComputeHunkDiffs splits a before → after change into context-3 hunks
// (dsh tool-fs computeHunkDiffs). Changes separated by at most twice the
// context share one hunk. Identical texts yield no hunks.
func ComputeHunkDiffs(path, before, after string) []FileDiff {
	ops := diffLines(splitDiffLines(before), splitDiffLines(after))
	var diffs []FileDiff
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(i-diffContext, 0)
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run == len(ops) || run-end > 2*diffContext {
				end = min(end+diffContext, len(ops))
				break
			}
			end = run
		}
		var oldLines, newLines []string
		for _, op := range ops[start:end] {
			text := strings.TrimSuffix(op.line, "\n")
			if op.kind != '+' {
				oldLines = append(oldLines, text)
			}
			if op.kind != '-' {
				newLines = append(newLines, text)
			}
		}
		d := FileDiff{Path: path, NewText: strings.Join(newLines, "\n")}
		if len(oldLines) > 0 {
			old := strings.Join(oldLines, "\n")
			d.OldText = &old
		}
		diffs = append(diffs, d)
		i = end
	}
	return diffs
}
