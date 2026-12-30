package fs

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go-harness/core/tools"
)

// Entry is one directory listing row (legacy Phase 2c shape; the
// dsh-parity types.go adds FsDirEntry on top of this so workspace-
// files-controller can return wire-aligned entries while the
// tool-fs layer keeps the simpler {Name, Dir, Size} row).
type Entry struct {
	Name string
	Dir  bool
	Size int64
}

// FileSystem is the abstract filesystem (dsh FileSystem, with
// v0.1.5-rc.2 parity additions). Local implements every method;
// tests may implement a fake. The pre-existing four methods keep
// their 2-argument shape; v0.1.5 adds expected guards to Write
// and Edit (createIfAbsent / replaceIfVersion) and the dsh
// file-content seams Stat / ReadBytes / ReadByteRange / StreamText
// / Contains / Resolve / ProcessPath / ProcessPathFromHostPath /
// FileURL.
type FileSystem interface {
	// Legacy four (signatures preserved so fs_bridge.go and the
	// original tool tests keep compiling).
	Read(ctx context.Context, path string) ([]byte, error)
	Write(ctx context.Context, path string, data []byte, expected FsWriteIntent) error
	List(ctx context.Context, dir string) ([]Entry, error)
	Exists(path string) bool

	// v0.1.5 parity (dsh fs/src/index.ts FileSystem).
	Edit(ctx context.Context, path, oldStr, newStr string, expected FsWriteIntent) error
	Resolve(path string) (FsTarget, error)
	Stat(ctx context.Context, path string) (FsPathInfo, error)
	ReadBytes(ctx context.Context, path string) ([]byte, error)
	ReadByteRange(ctx context.Context, path string, offset, length int64) ([]byte, error)
	StreamText(ctx context.Context, path string) (io.ReadCloser, error)
	Contains(root, child FsTarget) (bool, error)
	ProcessPath(target FsTarget) string
	ProcessPathFromHostPath(hostPath string) (FsTarget, error)
	FileURL(target FsTarget) string
}

// Local is the workspace-rooted implementation (dsh fs-local). All
// paths resolve inside root; traversal outside is rejected.
type Local struct {
	root string
}

// NewLocal creates the implementation rooted at root.
func NewLocal(root string) *Local {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	return &Local{root: abs}
}

// Root returns the workspace root.
func (l *Local) Root() string { return l.root }

// resolve maps a tool-supplied path into the workspace and rejects
// escapes. Returns the absolute host path.
func (l *Local) resolve(path string) (string, error) {
	var joined string
	if filepath.IsAbs(path) {
		joined = path
	} else {
		joined = filepath.Join(l.root, path)
	}
	rel, err := filepath.Rel(l.root, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("fs: path outside workspace: %s", path)
	}
	return joined, nil
}

// ResolvePath turns path into an absolute path under the workspace
// root, rejecting escapes. Mirrors the package-private resolve but is
// exported so non-fs tools (e.g. web_download) can reuse the same
// security boundary without going through Read/Write/List/Exists.
//
// For tools that should respect the calling session's cwd (dsh
// session-level workspace override), use ResolveCallPath so a session
// with header cwd != plugin root gets its own rooted view.
func (l *Local) ResolvePath(path string) (string, error) {
	return l.resolve(path)
}

// ResolveCallPath combines forCall and resolve in one shot. Returns
// an absolute path under the calling session's workspace (when
// Session carries a non-empty Header().Cwd) or the plugin-level
// root otherwise. Rejects paths that escape the resolved root.
// Exported so non-fs tools (e.g. web_download) can write to a
// per-session workspace without needing direct access to the
// per-call machinery.
func (l *Local) ResolveCallPath(rc tools.RunContext, path string) (string, error) {
	return l.ForCall(rc).resolve(path)
}

// Resolve turns a tool-supplied path into an FsTarget (dsh
// FileSystem.resolve). targetKey is the absolute host path;
// displayPath is the path relative to the workspace root.
func (l *Local) Resolve(path string) (FsTarget, error) {
	abs, err := l.resolve(path)
	if err != nil {
		return FsTarget{}, err
	}
	rel, err := filepath.Rel(l.root, abs)
	if err != nil {
		rel = abs
	}
	return FsTarget{TargetKey: abs, DisplayPath: rel}, nil
}

// Read reads a file inside the workspace.
func (l *Local) Read(_ context.Context, path string) ([]byte, error) {
	p, err := l.resolve(path)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// Write creates or overwrites a file inside the workspace, applying
// the dsh version-guarded write semantics:
//
//   - expected.Kind == "createIfAbsent": reject if the file already
//     exists (FS_STALE_VERSION). Lets the model create new files
//     without first reading them.
//   - expected.Kind == "replaceIfVersion": reject if stat.version
//     differs from expected.Version (FS_STALE_VERSION). Forces the
//     read-before-edit / version-guarded write pattern from
//     fs-observation-policy.
//
// When expected.Kind is empty, the executor treats it as
// createIfAbsent (the dsh write intent fallback) — callers that
// need explicit leniency must pass FsWriteIntent{Kind: "createIfAbsent"}.
func (l *Local) Write(_ context.Context, path string, data []byte, expected FsWriteIntent) error {
	p, err := l.resolve(path)
	if err != nil {
		return err
	}
	kind := expected.Kind
	if kind == "" {
		kind = IntentCreateIfAbsent
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	switch kind {
	case IntentCreateIfAbsent:
		// O_EXCL semantics: fail if file exists.
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			if os.IsExist(err) {
				return errFs(CodeFsNotObserved, fmt.Sprintf("cannot overwrite existing %q without reading it first", path), map[string]any{"path": path})
			}
			return err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	case IntentReplaceIfVersion:
		// CAS atomic via rename: write to <path>.tmp.<pid>, stat the
		// real file's current version, refuse if stale, otherwise
		// rename over. Race window is bounded by the rename itself.
		want := expected.Version
		if want == "" {
			return errFs(CodeFsStaleVersion, "replaceIfVersion requires a version", map[string]any{"path": path})
		}
		info, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				return errFs(CodeFsStaleVersion, fmt.Sprintf("cannot write %q: file no longer exists", path), map[string]any{"path": path})
			}
			return err
		}
		have := statVersion(info)
		if have != want {
			return errFs(CodeFsStaleVersion, fmt.Sprintf("cannot write %q: file changed since it was read", path), map[string]any{"path": path, "have": have, "want": want})
		}
		tmp := p + ".tmp." + strconv.Itoa(os.Getpid()) + "." + strconv.FormatInt(time.Now().UnixNano(), 36)
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return nil
	default:
		return errFs(CodeFsStaleVersion, "unknown intent kind: "+kind, map[string]any{"path": path, "kind": kind})
	}
}

// Edit is the v0.1.5 dsh FsEdit equivalent: read, locate a unique
// occurrence of oldStr, replace with newStr, then Write with the
// expected guard. Returns FS_STALE_VERSION when the observed version
// no longer matches; returns FS_NOT_FOUND when oldStr is absent;
// returns a "non-unique" error when oldStr appears more than once.
func (l *Local) Edit(ctx context.Context, path, oldStr, newStr string, expected FsWriteIntent) error {
	p, err := l.resolve(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return errFs(CodeFsNotFound, "file missing for edit", map[string]any{"path": path})
		}
		return err
	}
	count := bytes.Count(data, []byte(oldStr))
	if count == 0 {
		return errFs(CodeFsEditNotFound, fmt.Sprintf("old_string was not found in %q", path), nil)
	}
	if count > 1 {
		return errFs(CodeFsAmbiguousEdit, fmt.Sprintf("old_string matched %d times in %q; provide a more specific old_string or set replace_all to true", count, path), nil)
	}
	updated := bytes.Replace(data, []byte(oldStr), []byte(newStr), 1)
	return l.Write(ctx, path, updated, expected)
}

// List lists a directory inside the workspace.
func (l *Local) List(_ context.Context, dir string) ([]Entry, error) {
	p, err := l.resolve(dir)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(des))
	for _, de := range des {
		info, ierr := de.Info()
		size := int64(0)
		if ierr == nil {
			size = info.Size()
		}
		out = append(out, Entry{Name: de.Name(), Dir: de.IsDir(), Size: size})
	}
	slices.SortFunc(out, func(a, b Entry) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// Stat returns FsPathInfo for one workspace path. The version is
// "<mtime-ns>:<size>" — both pieces matter: mtime alone misses a
// zero-byte rewrite, size alone misses a same-length overwrite.
func (l *Local) Stat(_ context.Context, path string) (FsPathInfo, error) {
	p, err := l.resolve(path)
	if err != nil {
		return FsPathInfo{}, err
	}
	info, err := os.Stat(p)
	if err != nil {
		return FsPathInfo{}, err
	}
	target, _ := l.Resolve(path) // already validated above
	return FsPathInfo{
		Target: target,
		Info: FsInfo{
			Version: statVersion(info),
			Size:    info.Size(),
			Kind:    kindOf(info),
		},
	}, nil
}

// ReadBytes reads the entire file content (dsh FileSystem.readBytes).
// workspaceFiles.readAll uses this for binary previews (PDF / image).
func (l *Local) ReadBytes(ctx context.Context, path string) ([]byte, error) {
	return l.Read(ctx, path)
}

// ReadByteRange reads a [offset, offset+length) byte window
// (dsh FileSystem.readByteRange). Negative or zero length means
// "until EOF".
func (l *Local) ReadByteRange(_ context.Context, path string, offset, length int64) ([]byte, error) {
	p, err := l.resolve(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if offset < 0 {
		offset = 0
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	if length <= 0 {
		return io.ReadAll(f)
	}
	buf := make([]byte, length)
	n, err := io.ReadFull(f, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return buf[:n], nil
	}
	return buf, err
}

// StreamText opens a streaming reader over the file (dsh
// FileSystem.streamText). workspaceFiles.read walks the stream
// line-by-line without buffering the whole file.
func (l *Local) StreamText(_ context.Context, path string) (io.ReadCloser, error) {
	p, err := l.resolve(path)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// Contains answers whether child sits inside root (dsh
// FileSystem.contains). workspaceFiles.list uses this to enforce
// workspace containment on directory listings.
func (l *Local) Contains(root, child FsTarget) (bool, error) {
	if root.TargetKey == "" {
		return false, nil
	}
	if child.TargetKey == "" {
		return false, nil
	}
	rel, err := filepath.Rel(root.TargetKey, child.TargetKey)
	if err != nil {
		return false, err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, nil
	}
	return true, nil
}

// ProcessPath returns the canonical host path for one target (dsh
// FileSystem.processPath). For Local, that is the absolute path
// stored in target.TargetKey.
func (l *Local) ProcessPath(target FsTarget) string {
	return target.TargetKey
}

// ProcessPathFromHostPath converts an absolute host path back into
// an FsTarget (dsh FileSystem.processPathFromHostPath). Used by
// ui-deliverables native-open to verify a host path resolves inside
// the session workspace.
func (l *Local) ProcessPathFromHostPath(hostPath string) (FsTarget, error) {
	if hostPath == "" {
		return FsTarget{}, errFs(CodeFsNotFound, "empty host path", nil)
	}
	abs, err := filepath.Abs(hostPath)
	if err != nil {
		abs = hostPath
	}
	rel, err := filepath.Rel(l.root, abs)
	if err != nil {
		rel = abs
	}
	return FsTarget{TargetKey: abs, DisplayPath: rel}, nil
}

// FileURL returns a file:// URL for the target (dsh
// FileSystem.fileUrl). dsh uses this for PDF iframe `src` and
// image Blob fallbacks; the Local backend hands back a plain
// file URL.
func (l *Local) FileURL(target FsTarget) string {
	if target.TargetKey == "" {
		return ""
	}
	// On Windows, file:///C:/path requires a leading slash before
	// the drive; url.PathEscape handles the segments.
	return "file://" + filepath.ToSlash(target.TargetKey)
}

// Exists reports whether a path exists inside the workspace.
func (l *Local) Exists(path string) bool {
	p, err := l.resolve(path)
	if err != nil {
		return false
	}
	_, err = os.Stat(p)
	return err == nil
}

// ForCall returns the filesystem rooted at the calling session's workspace.
// Calls without a session working directory keep the plugin-level root.
func (l *Local) ForCall(rc tools.RunContext) *Local {
	if rc.Session != nil {
		if cwd := rc.Session.Header().Cwd; cwd != "" {
			return NewLocal(cwd)
		}
	}
	return l
}

// statVersion builds one FsVersion token from an os.FileInfo.
// Using mtime-ns plus size means same-second rewrites with the same
// length still produce a different version.
func statVersion(info os.FileInfo) string {
	mtimeNs := int64(0)
	if mt := info.ModTime(); !mt.IsZero() {
		mtimeNs = mt.UnixNano()
	}
	return strconv.FormatInt(mtimeNs, 10) + ":" + strconv.FormatInt(info.Size(), 10)
}

// kindOf maps an os.FileInfo to the dsh FsInfo "kind" string.
func kindOf(info os.FileInfo) string {
	mode := info.Mode()
	switch {
	case mode.IsRegular():
		return KindFile
	case mode.IsDir():
		return KindDirectory
	case mode&os.ModeSymlink != 0:
		return KindSymlink
	default:
		return KindOther
	}
}
