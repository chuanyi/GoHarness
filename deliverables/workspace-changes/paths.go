package workspacechanges

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// toPosix is the slash-separated form of a native path (dsh toPosix).
func toPosix(path string) string { return filepath.ToSlash(path) }

// isInside reports whether path is root or lies under it (dsh isInside).
// filepath.Rel compares case-insensitively on Windows.
func isInside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// relPath is filepath.Rel with "" for the root itself (node path.relative).
func relPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return ""
	}
	return rel
}

// pathKey identifies one absolute path across spellings: Windows paths are
// case-insensitive, and git reports the repository root in its own casing
// while the Session header keeps the user's.
func pathKey(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(filepath.Clean(path))
	}
	return filepath.Clean(path)
}

// canonicalPath resolves symlinks; a path that does not exist yet resolves
// through its nearest existing ancestor, so a file created through a
// directory symlink has the same canonical spelling before and after it
// exists (dsh canonicalPath).
func canonicalPath(path string) string {
	var missing []string
	head := path
	for {
		if real, err := filepath.EvalSymlinks(head); err == nil {
			return filepath.Join(append([]string{real}, missing...)...)
		}
		parent := filepath.Dir(head)
		if parent == head || filepath.Dir(parent) == parent {
			return path
		}
		missing = append([]string{filepath.Base(head)}, missing...)
		head = parent
	}
}

// temporaryRoots are the temporary directories a workspace-write sandbox
// grants, each also in its symlink-resolved form (dsh temporaryRoots).
func temporaryRoots() []string {
	seen := map[string]bool{}
	var roots []string
	for _, root := range []string{"/tmp", os.TempDir()} {
		for _, r := range []string{root, canonicalPath(root)} {
			if !seen[r] {
				seen[r] = true
				roots = append(roots, r)
			}
		}
	}
	return roots
}

// isTemporaryPath reports whether a file lives under a temporary root.
func isTemporaryPath(path string, roots []string) bool {
	for _, root := range roots {
		if filepath.IsAbs(root) && isInside(root, path) {
			return true
		}
	}
	return false
}

// displayPathOf is the sort key and label of a changed file: relative to the
// working directory for workspace and repository files, `~/...` under the
// home directory, otherwise the absolute path; always slash-separated.
func displayPathOf(absolute, cwd, root, home string) string {
	if isInside(cwd, absolute) || isInside(root, absolute) {
		return toPosix(relPath(cwd, absolute))
	}
	if home != "" && isInside(home, absolute) {
		return "~/" + toPosix(relPath(home, absolute))
	}
	return toPosix(absolute)
}

// durablePathOf is the `path` field: relative inside the working directory,
// absolute elsewhere.
func durablePathOf(absolute, cwd string) string {
	if isInside(cwd, absolute) {
		return toPosix(relPath(cwd, absolute))
	}
	return absolute
}
