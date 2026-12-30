package workspacechanges

import (
	"context"
	"crypto/sha1" // Git blob identity, not authentication.
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go-harness/core/tools"
)

// One bounded ledger per turn, owned by the recorder worker. Never retain
// arguments, result text or contexts. A broken chain stays broken.
type writeEvidence struct {
	paths map[string]*writeChain
	calls map[string]*writeChain
}

type writeChain struct {
	path, first, last       string
	pending, name, expected string
	canceled                <-chan struct{}
	broken                  bool
}

const absentOID = "0000000000000000000000000000000000000000"

func blobID(data []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Empty means unknown, distinct from absent and from an empty file.
func diskID(path string, limit int) string {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return absentOID
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return ""
	}
	return blobID(data)
}

func (e *writeEvidence) begin(in tools.ExecutionInput, path, before string, env *recorderEnv) {
	if e.paths == nil {
		e.paths = make(map[string]*writeChain)
		e.calls = make(map[string]*writeChain)
	}
	key := pathKey(path)
	c := e.paths[key]
	if c == nil {
		if len(e.paths) >= env.maxFiles {
			return
		}
		c = &writeChain{path: path}
		e.paths[key] = c
	}
	if prior := e.calls[in.CallID]; prior != nil {
		prior.broken = true
		c.broken = true
	}
	if c.broken || c.pending != "" || in.CallID == "" || len(e.calls) >= env.maxFiles {
		c.broken = true
		return
	}
	if before == "" || (c.last != "" && c.last != before) {
		c.broken = true
		return
	}
	if c.first == "" {
		c.first = before
	}
	c.last = before
	c.pending, c.name = in.CallID, in.Name
	e.calls[in.CallID] = c
	if in.Signal != nil {
		c.canceled = in.Signal.Done()
	}
	args, _ := in.Arguments.(map[string]any)
	if in.Name == "edit" {
		return
	}
	content, ok := args["content"].(string)
	if in.Name == "str_replace_editor" {
		content, ok = args["file_text"].(string)
		ok = ok && args["command"] == "create" && before == absentOID
	}
	if !ok || len(content) > env.maxFileBytes {
		c.broken = true
		return
	}
	c.expected = blobID([]byte(content))
}

func (e *writeEvidence) finish(data map[string]any, cwd string, limit int) {
	id, _ := data["callId"].(string)
	c := e.calls[id]
	if c == nil || c.broken {
		return
	}
	// Duplicate, failed, canceled and incomplete results invalidate this path.
	c.broken = true
	select {
	case <-c.canceled:
		return
	default:
	}
	msg, _ := data["message"].(map[string]any)
	v, _ := data["value"].(map[string]any)
	if c.pending != id || data["name"] != c.name || msg["role"] != "tool" || msg["toolCallId"] != id || (msg["isError"] != nil && msg["isError"] != false) {
		return
	}
	p := nonBlank(v["path"])
	if p == "" {
		return
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	if pathKey(canonicalPath(p)) != pathKey(c.path) {
		return
	}

	if c.name == "str_replace_editor" {
		if v["created"] != true {
			return
		}
	} else {
		// edit/write return LF-normalized text. Don't guess when the raw
		// preimage or requested bytes differ from the returned representation.
		before, ok := v["before"].(string)
		if c.last == absentOID {
			if c.name != "write" || v["operation"] != "create" || v["before"] != nil {
				return
			}
		} else if !ok || len(before) > limit || blobID([]byte(before)) != c.last || (c.name == "write" && v["operation"] != "update") {
			return
		}
		after, ok := v["after"].(string)
		if !ok || len(after) > limit {
			return
		}
		oid := blobID([]byte(after))
		if c.name == "write" && oid != c.expected {
			return
		}
		c.expected = oid
	}
	c.last = c.expected
	c.pending, c.expected, c.canceled = "", "", nil
	c.broken = false
}

// Compare object IDs in one metadata-only tree diff, never scan the
// workspace again. Any lookup failure leaves the normal list untouched.
func (e *writeEvidence) verified(ctx context.Context, b *baseline, after string, limit int) map[string]bool {
	if len(e.calls) == 0 || b.tree == after {
		return nil
	}
	r, err := b.git.run(ctx, []string{"diff-tree", "-r", "--raw", "--no-abbrev", "--no-renames", "-z", b.tree, after}, gitRunOptions{cwd: b.ws.root, env: b.ws.env})
	if err != nil || r.exitCode != 0 || r.truncated {
		return nil
	}
	fields := strings.Split(r.stdout, "\x00")
	if len(fields)%2 != 1 || fields[len(fields)-1] != "" {
		return nil
	}
	verified := map[string]bool{}
	for i := 0; i < len(fields)-1; i += 2 {
		path := fields[i+1]
		abs := filepath.Join(b.ws.root, filepath.FromSlash(path))
		c := e.paths[pathKey(abs)]
		if c == nil || c.broken || c.pending != "" {
			continue
		}
		// :oldmode newmode oldoid newoid status NUL path NUL
		f := strings.Fields(fields[i])
		if len(f) != 5 || f[2] != c.first || f[3] != c.last {
			continue
		}
		created := f[4] == "A" && f[0] == ":000000"
		updated := f[4] == "M" && f[0] == ":"+f[1]
		if (!created && !updated) || (f[1] != "100644" && f[1] != "100755") {
			continue
		}
		verified[path] = diskID(abs, limit) == c.last
	}
	return verified
}
