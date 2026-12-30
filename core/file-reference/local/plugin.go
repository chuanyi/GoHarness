// Package file-reference-local is the host-local implementation of the
// file-reference Service. It does a capped, ranked walk of the session's
// cwd; the dsh equivalent (packages/context/file-reference-local/src/
// search.ts) uses an amortized fuzzy index; we keep the simpler walk
// until volume or latency justify the index.
package filereferencelocal

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	filereference "go-harness/core/file-reference"
)

// PluginName is the loader.Register key (the dsh equivalent is
// 'file-reference-local'; we mirror that name here).
const PluginName = "file-reference-local"

// defaultMaxResults caps the candidate list. dsh default-candidate-limit
// is configurable per route; we hard-code 50 here and let the host
// truncate in the wire handler if it wants a tighter bound.
const defaultMaxResults = 50

// defaultMaxWalkDepth bounds the recursive walk so accidental runs on a
// mount with millions of files (e.g. /usr) cannot stall a keystroke.
// dsh has no equivalent cap; the host's cwd is the implicit fence.
const defaultMaxWalkDepth = 12

// defaultExcludeNames is the dsh default exclusion list (packages/
// context/file-reference-local/src/search.ts). Adding a name here also
// matches as a path segment; we do not interpret any of these as
// globs/extensions on purpose.
var defaultExcludeNames = map[string]struct{}{
	".git":          {},
	"node_modules":  {},
	"dist":          {},
	"build":         {},
	"out":           {},
	"coverage":      {},
	"target":        {},
	".next":         {},
	".nuxt":         {},
	".turbo":        {},
	".venv":         {},
	"__pycache__":   {},
	".pytest_cache": {},
	".mypy_cache":   {},
	".gradle":       {},
}

// LocalService implements filereference.Service by walking the cwd.
type LocalService struct{}

// init wires the loader so `import _ "go-harness/core/file-reference-local"`
// registers the plugin (boot/register.go does that import).
func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	_, err := ctx.Provide(filereference.ServiceName, &LocalService{}, nil)
	if err != nil {
		return err
	}
	return nil
}

// List walks agent.Cwd and returns up to defaultMaxResults candidates
// ranked by prefix match > substring match > shorter path. Directories
// are emitted as Candidate with kind="directory" and a trailing slash
// in Path (matching the dsh `formatFileMention` open-quote rule).
//
// The walk is best-effort: permission errors on a single subtree are
// swallowed (matches dsh behavior) so a single unreadable directory
// doesn't blank the whole list.
func (s *LocalService) List(ctx context.Context, agent filereference.AgentCtx, query string) ([]filereference.Candidate, error) {
	root := agent.Cwd
	if root == "" {
		// No cwd → empty list, not an error. The frontend renders an
		// empty mention menu gracefully (see dsh ui-reference).
		return []filereference.Candidate{}, nil
	}
	// Defensive: refuse to walk outside the host's filesystem root.
	// filepath.Abs on "" returns the process cwd which we don't want.
	if !filepath.IsAbs(root) {
		return []filereference.Candidate{}, nil
	}

	q := strings.ToLower(strings.TrimSpace(query))
	type hit struct {
		path string
		kind filereference.Kind
		// rank score: lower is better
		score int
	}
	hits := make([]hit, 0, 64)

	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// Skip unreadable subtrees (matches dsh behavior).
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Bail on cancellation (matches the Signal contract).
		if agent.Signal != nil {
			select {
			case <-agent.Signal.Done():
				return context.Canceled
			default:
			}
		}
		// Depth guard. We approximate depth by counting separators
		// below root; one separator per nested level.
		if p != root {
			rel, rerr := filepath.Rel(root, p)
			if rerr == nil {
				if strings.Count(rel, string(os.PathSeparator)) > defaultMaxWalkDepth {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
		}
		base := d.Name()
		if _, skip := defaultExcludeNames[base]; skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if base == "" {
			return nil
		}
		// Skip the root itself; the frontend never @-mentions "."
		if p == root {
			return nil
		}

		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		// Normalize to forward-slash form for matching and display: the
		// user types `src/` and we want a hit regardless of OS path
		// separator. Walk keys also count on the slash form so the
		// depth guard below stays consistent with the wire output.
		relSlash := filepath.ToSlash(rel)
		relLower := strings.ToLower(relSlash)
		var score int
		switch {
		case q == "":
			// Show cwd-rooted entries shallow-first when query empty
			score = 1000 + strings.Count(relSlash, "/")
		case strings.HasPrefix(relLower, q):
			score = 0
		case strings.Contains(relLower, q):
			score = 100 + strings.Index(relLower, q)
		default:
			// No match on path; do not emit.
			return nil
		}

		kind := filereference.KindFile
		displayPath := relSlash
		if d.IsDir() {
			kind = filereference.KindDirectory
			displayPath = displayPath + "/"
		}
		hits = append(hits, hit{path: displayPath, kind: kind, score: score})
		return nil
	})
	if walkErr != nil && walkErr != context.Canceled {
		// Treat walk errors as "no results" rather than a hard failure;
		// the @-trigger degrades to empty rather than erroring out.
		return []filereference.Candidate{}, nil
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score < hits[j].score
		}
		return hits[i].path < hits[j].path
	})
	if len(hits) > defaultMaxResults {
		hits = hits[:defaultMaxResults]
	}

	out := make([]filereference.Candidate, 0, len(hits))
	for _, h := range hits {
		out = append(out, filereference.Candidate{Path: h.path, Kind: h.kind})
	}
	return out, nil
}
