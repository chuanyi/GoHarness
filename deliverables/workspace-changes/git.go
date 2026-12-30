package workspacechanges

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go-harness/host/subprocess"
)

// stderrTailBytes is the retained stderr for diagnostics.
const stderrTailBytes = 16 * 1024

// gitResult holds settled command facts; a nonzero exit is a result, not an
// error.
type gitResult struct {
	exitCode  int
	stdout    string
	stderr    string
	truncated bool // stdout exceeded the cap
}

type gitRunOptions struct {
	cwd      string
	env      map[string]string
	stdin    string
	hasStdin bool
	maxBytes int // 0 = the runner's outputMaxBytes
}

// gitRunner runs one resolved git executable with a scrubbed environment,
// a timeout, and bounded output (dsh GitRunner).
type gitRunner struct {
	executable     string
	timeout        time.Duration
	outputMaxBytes int
}

// cappedBuffer keeps the first max bytes and records overflow.
type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if room <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

// gitEnv is the scrubbed parent environment plus the fixed git settings dsh
// passes (no ambient config injection, no prompts, no optional locks, C
// locale) and the per-command extras.
func gitEnv(extra map[string]string) []string {
	env := subprocess.ScrubbedParentEnv()
	for k := range env {
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") ||
			upper == "GIT_DIR" || upper == "GIT_WORK_TREE" || upper == "GIT_INDEX_FILE" ||
			upper == "GIT_OBJECT_DIRECTORY" || upper == "GIT_ALTERNATE_OBJECT_DIRECTORIES" {
			delete(env, k)
		}
	}
	env["GIT_CONFIG_COUNT"] = "0"
	env["GIT_TERMINAL_PROMPT"] = "0"
	env["GIT_OPTIONAL_LOCKS"] = "0"
	env["LC_ALL"] = "C"
	for k, v := range extra {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// run runs `git <args>` to completion. It fails when the command times out,
// is canceled, or cannot start.
func (g *gitRunner) run(ctx context.Context, args []string, o gitRunOptions) (gitResult, error) {
	tctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, g.executable, args...) //nolint:gosec // git with argv, never shell-interpreted
	subprocess.HideConsole(cmd)
	cmd.Dir = o.cwd
	cmd.Env = gitEnv(o.env)
	cmd.WaitDelay = 2 * time.Second
	limit := o.maxBytes
	if limit <= 0 {
		limit = g.outputMaxBytes
	}
	stdout := &cappedBuffer{max: limit}
	stderr := &cappedBuffer{max: stderrTailBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if o.hasStdin {
		cmd.Stdin = strings.NewReader(o.stdin)
	}
	err := cmd.Run()
	if tctx.Err() != nil {
		if ctx.Err() != nil {
			return gitResult{}, fmt.Errorf("git %s was aborted", strings.Join(args, " "))
		}
		return gitResult{}, fmt.Errorf("git %s timed out after %s", strings.Join(args, " "), g.timeout)
	}
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return gitResult{}, err
		}
		code = exit.ExitCode()
	}
	return gitResult{exitCode: code, stdout: stdout.buf.String(), stderr: stderr.buf.String(), truncated: stdout.truncated}, nil
}

func gitOK(r gitResult, what string) (gitResult, error) {
	if r.exitCode != 0 {
		return r, fmt.Errorf("%s failed: %s", what, strings.TrimSpace(r.stderr))
	}
	return r, nil
}

// gitWorkspace is the repository enclosing a Session working directory and
// the private directory its snapshots write to (dsh GitWorkspace).
type gitWorkspace struct {
	root     string // repository top level; diff paths are relative to it
	storage  *snapshots
	scratch  string            // private object store and scratch indexes
	env      map[string]string // routes object writes privately, reads through the repository
	excludes []string          // work-tree paths every snapshot skips
}

var notARepository = regexp.MustCompile(`(?i)not a git repository`)

func resolveFrom(cwd, p string) string {
	p = filepath.FromSlash(strings.TrimRight(p, "\r"))
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(cwd, p)
}

// locateGitWorkspace finds the repository enclosing cwd and prepares the
// private directory its snapshots write to; the repository's object store is
// attached read-only as an alternate. A directory outside any repository
// yields nil.
func locateGitWorkspace(ctx context.Context, git *gitRunner, cwd string, scratch func() (string, error)) (*gitWorkspace, error) {
	found, err := git.run(ctx, []string{"rev-parse", "--show-toplevel", "--git-path", "objects"}, gitRunOptions{cwd: cwd})
	if err != nil {
		return nil, err
	}
	if found.exitCode == 128 && notARepository.MatchString(found.stderr) {
		return nil, nil
	}
	if _, err := gitOK(found, "git rev-parse"); err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(found.stdout, "\r\n"), "\n")
	if len(lines) < 2 {
		return nil, fmt.Errorf("git rev-parse: unexpected output %q", found.stdout)
	}
	root, repoObjects := resolveFrom(cwd, lines[0]), resolveFrom(cwd, lines[1])
	dir, err := scratch()
	if err != nil {
		return nil, err
	}
	dir = canonicalPath(dir)
	objects := filepath.Join(dir, "objects")
	if err := os.MkdirAll(objects, 0o700); err != nil {
		return nil, err
	}
	var excludes []string
	if isInside(root, dir) {
		excludes = []string{toPosix(relPath(root, dir))}
	}
	return &gitWorkspace{
		root: root, scratch: dir, excludes: excludes,
		env: map[string]string{"GIT_OBJECT_DIRECTORY": objects, "GIT_ALTERNATE_OBJECT_DIRECTORIES": repoObjects},
	}, nil
}

func withEnv(base map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(base)+1)
	for bk, bv := range base {
		out[bk] = bv
	}
	out[k] = v
	return out
}

// snapshotTree writes the complete work tree (untracked and modified files,
// not ignored ones) as a tree object through a private index seeded from
// the repository's index. The repository's index, object store, work tree,
// and refs stay unchanged (dsh snapshotTree).
func snapshotTree(ctx context.Context, git *gitRunner, ws *gitWorkspace) (result string, err error) {
	root, err := ws.storage.sessionRoot(filepath.Base(ws.scratch))
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	scratch, err := os.MkdirTemp(ws.scratch, "index-")
	if err != nil {
		return "", err
	}
	defer func() {
		e := removeTree(root, filepath.Base(scratch), "index")
		if e != nil {
			err = errors.Join(err, fmt.Errorf("clean temporary index: %w", e))
		}
	}()
	index := filepath.Join(scratch, "index")
	env := withEnv(ws.env, "GIT_INDEX_FILE", index)
	if err := seedIndex(ctx, git, ws, env); err != nil {
		return "", err
	}
	args := []string{"add", "--all"}
	if len(ws.excludes) > 0 {
		args = append(args, "--", ".")
		for _, p := range ws.excludes {
			args = append(args, ":(exclude)"+p)
		}
	}
	added, err := git.run(ctx, args, gitRunOptions{cwd: ws.root, env: env})
	if err != nil {
		return "", err
	}
	if _, err := gitOK(added, "git add in "+ws.root); err != nil {
		return "", err
	}
	tree, err := git.run(ctx, []string{"write-tree"}, gitRunOptions{cwd: ws.root, env: env})
	if err != nil {
		return "", err
	}
	if _, err := gitOK(tree, "git write-tree"); err != nil {
		return "", err
	}
	return strings.TrimSpace(tree.stdout), nil
}

// Import tracked names, modes and object IDs, never cached stat data. A
// copied index can silently reuse a staged blob for a same-size rewrite
// with a preserved mtime. Starting completely empty would lose tracked
// files that now match ignore rules, and executable modes on Windows.
func seedIndex(ctx context.Context, git *gitRunner, ws *gitWorkspace, env map[string]string) error {
	entries, err := git.run(ctx, []string{"ls-files", "-t", "--stage", "-z"}, gitRunOptions{cwd: ws.root, env: ws.env})
	if err != nil {
		return err
	}
	if _, err := gitOK(entries, "git ls-files for snapshot"); err != nil {
		return err
	}
	if entries.truncated {
		return errors.New("snapshot index listing exceeds output limit")
	}
	if entries.stdout == "" {
		return nil
	}
	var seed strings.Builder
	seed.Grow(len(entries.stdout))
	for rest := entries.stdout; rest != ""; {
		entry, tail, ok := strings.Cut(rest, "\x00")
		// S (skip-worktree) and M (unmerged) cannot be replayed as
		// ordinary tracked files without potentially inventing changes.
		if !ok || !strings.HasPrefix(entry, "H ") {
			return errors.New("incomplete or unsupported snapshot index (sparse or unmerged entries)")
		}
		seed.WriteString(entry[2:])
		seed.WriteByte(0)
		rest = tail
	}
	result, err := git.run(ctx, []string{"update-index", "-z", "--index-info"}, gitRunOptions{
		cwd: ws.root, env: env, stdin: seed.String(), hasStdin: true,
	})
	if err != nil {
		return err
	}
	_, err = gitOK(result, "git update-index for snapshot")
	return err
}

// treeBlob is the blob a snapshot tree holds at one path.
type treeBlob struct {
	oid  string
	size int
}

var lsTreeEntry = regexp.MustCompile(`^\d+ (\S+) ([0-9a-f]+) +(\d+)\t`)

// blobAt returns the blob a tree holds at path, or nil when the tree holds
// nothing there (or a gitlink / tree).
func blobAt(ctx context.Context, git *gitRunner, ws *gitWorkspace, tree, path string) (*treeBlob, error) {
	// Literal pathspecs keep `*`, `?`, and `[` in a file name from selecting another entry.
	r, err := git.run(ctx, []string{"ls-tree", "-z", "-l", tree, "--", path}, gitRunOptions{cwd: ws.root, env: withEnv(ws.env, "GIT_LITERAL_PATHSPECS", "1")})
	if err != nil {
		return nil, err
	}
	if _, err := gitOK(r, "git ls-tree"); err != nil {
		return nil, err
	}
	entry := strings.SplitN(r.stdout, "\x00", 2)[0]
	m := lsTreeEntry.FindStringSubmatch(entry)
	if m == nil || m[1] != "blob" {
		return nil, nil
	}
	size, _ := strconv.Atoi(m[3])
	return &treeBlob{oid: m[2], size: size}, nil
}

// blobText is the text of one blob whose size was checked against maxBytes.
func blobText(ctx context.Context, git *gitRunner, ws *gitWorkspace, oid string, maxBytes int) (string, error) {
	r, err := git.run(ctx, []string{"cat-file", "blob", oid}, gitRunOptions{cwd: ws.root, env: ws.env, maxBytes: maxBytes})
	if err != nil {
		return "", err
	}
	if _, err := gitOK(r, "git cat-file"); err != nil {
		return "", err
	}
	if r.truncated {
		return "", fmt.Errorf("blob %s exceeds %d bytes", oid, maxBytes)
	}
	return r.stdout, nil
}

// diffTrees returns per-file line counts between two snapshot trees, with
// renames detected.
func diffTrees(ctx context.Context, git *gitRunner, ws *gitWorkspace, before, after string) ([]numstatEntry, error) {
	if before == after {
		return nil, nil
	}
	// Even diff-tree --numstat can substitute worktree bytes for an
	// indexed blob on a stat match. Compare only the two object trees.
	env := withEnv(ws.env, "GIT_INDEX_FILE", filepath.Join(ws.scratch, "no-index"))
	r, err := git.run(ctx, []string{"diff-tree", "-r", "-M", "-z", "--raw", "--no-abbrev", "--numstat", before, after}, gitRunOptions{cwd: ws.root, env: env})
	if err != nil {
		return nil, err
	}
	// Extra status metadata must not lower the existing summary size limit.
	if r.truncated && r.exitCode == 0 {
		r, err = git.run(ctx, []string{"diff-tree", "-r", "-M", "-z", "--numstat", before, after}, gitRunOptions{cwd: ws.root, env: env})
		if err != nil {
			return nil, err
		}
	}
	if _, err := gitOK(r, "git diff-tree"); err != nil {
		return nil, err
	}
	if r.truncated {
		return nil, fmt.Errorf("git diff-tree output exceeded the configured cap")
	}
	return parseNumstat(r.stdout)
}

// gitlinkPaths are the work-tree directories the index records as gitlinks
// (nested repositories and submodules).
func gitlinkPaths(ctx context.Context, git *gitRunner, ws *gitWorkspace) ([]string, error) {
	r, err := git.run(ctx, []string{"ls-files", "-z", "--stage"}, gitRunOptions{cwd: ws.root, env: ws.env})
	if err != nil {
		return nil, err
	}
	if _, err := gitOK(r, "git ls-files"); err != nil {
		return nil, err
	}
	var links []string
	for _, entry := range strings.Split(r.stdout, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			if i := strings.IndexByte(entry, '\t'); i >= 0 {
				links = append(links, entry[i+1:])
			}
		}
	}
	return links, nil
}

// ignoredPaths is the subset of work-tree paths the repository ignores;
// tracked files are never reported.
func ignoredPaths(ctx context.Context, git *gitRunner, ws *gitWorkspace, paths []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(paths) == 0 {
		return out, nil
	}
	r, err := git.run(ctx, []string{"check-ignore", "-z", "--stdin"}, gitRunOptions{
		cwd: ws.root, env: ws.env, stdin: strings.Join(paths, "\x00") + "\x00", hasStdin: true,
	})
	if err != nil {
		return nil, err
	}
	if r.exitCode == 1 {
		return out, nil
	}
	if _, err := gitOK(r, "git check-ignore"); err != nil {
		return nil, err
	}
	for _, p := range strings.Split(r.stdout, "\x00") {
		if p != "" {
			out[p] = true
		}
	}
	return out, nil
}
