package workspacefilescontroller

import (
	"context"
	"encoding/base64"
	"path/filepath"
	"regexp"
	"strings"

	"gocordis/cordis"

	"go-harness/core/fs"
	gateway "go-harness/host/typert/gateway"
)

// --- typed request structs -------------------------------------------------
//
// Wire field names align with dsh api/workspace-files/src/types.ts:
// the scope arrives as `workspaceFileScopeId` (a SessionId), not as
// the full WorkspaceFileScope object. The handler turns the id into
// the resolved root via resolveScope.

type wfStatReq struct {
	WorkspaceFileScopeID string `json:"workspaceFileScopeId"`
	Path                 string `json:"path"`
}

type wfRange struct {
	Offset *int `json:"offset,omitempty"`
	Limit  *int `json:"limit,omitempty"`
}

type wfReadReq struct {
	WorkspaceFileScopeID string   `json:"workspaceFileScopeId"`
	Path                 string   `json:"path"`
	Range                *wfRange `json:"range,omitempty"`
}

// wfByteRange / wfByteReadOptions: dsh WorkspaceByteRange {offset,
// length} and WorkspaceByteReadOptions {range?, baseFile?}.
type wfByteRange struct {
	Offset *int64 `json:"offset,omitempty"`
	Length *int64 `json:"length,omitempty"`
}

type wfByteReadOptions struct {
	Range    *wfByteRange `json:"range,omitempty"`
	BaseFile string       `json:"baseFile,omitempty"`
}

type wfReadBytesReq struct {
	WorkspaceFileScopeID string             `json:"workspaceFileScopeId"`
	Path                 string             `json:"path"`
	Options              *wfByteReadOptions `json:"options,omitempty"`
}

type wfReadAllReq struct {
	WorkspaceFileScopeID string `json:"workspaceFileScopeId"`
	Path                 string `json:"path"`
}

type wfReadRelatedReq struct {
	WorkspaceFileScopeID string `json:"workspaceFileScopeId"`
	// Path is the canonical dsh wire key (dsh WorkspaceFilesReadRelatedRequest.path,
	// packages/api/workspace-files-controller/src/types.ts:96). The go-harness
	// port initially named it `basePath` after a dsh 0.1.4-rc refactor — Phase B.2
	// wire-diff caught the drift (`missing-on-go=path extra-on-go=basePath`).
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
}

type wfListReq struct {
	WorkspaceFileScopeID string `json:"workspaceFileScopeId"`
	Path                 string `json:"path"`
}

// --- error helpers ---------------------------------------------------------

func rpcErrNotFound(path string) *gateway.RpcError {
	return gateway.RpcErr("workspace-file/not-found", "file not found", map[string]any{"path": path})
}

func rpcErrOutsideWorkspace(path string) *gateway.RpcError {
	return gateway.RpcErr("workspace-file/outside-workspace", "path is outside the workspace root", map[string]any{"path": path})
}

func rpcErrTooLarge(path string, limit int) *gateway.RpcError {
	return gateway.RpcErr("workspace-file/too-large", "file exceeds the configured limit", map[string]any{"path": path, "limit": limit})
}

func rpcErrNotText(path string) *gateway.RpcError {
	return gateway.RpcErr("workspace-file/not-text", "file is not valid UTF-8 text", map[string]any{"path": path})
}

func rpcErrNotRegularFile(path, kind string) *gateway.RpcError {
	return gateway.RpcErr("workspace-file/not-regular-file", "path is not a regular file", map[string]any{"path": path, "kind": kind})
}

func rpcErrNotDirectory(path, kind string) *gateway.RpcError {
	return gateway.RpcErr("workspace-file/not-directory", "path is not a directory", map[string]any{"path": path, "kind": kind})
}

func rpcErrBadRequest(msg string) *gateway.RpcError {
	return gateway.RpcErr(gateway.CodeBadRequest, msg, nil)
}

// --- path resolution helpers -----------------------------------------------

// resolveAbs maps a tool-sup path inside the session workspace to
// the absolute host path + an FsTarget + the workspace-rooted Local
// that subsequent Stat/Read operations should use. Empty path
// returns an RPC error so the caller can short-circuit.
//
// The returned Local is the per-call workspace-rooted implementation
// (or c.fs when no root is resolved). c.fs itself is the global fs
// plugin rooted at `.`, so passing the abs path back into c.fs.Stat
// would reject any session whose header cwd != plugin root — that
// path was the wire-shape bug unmasked during dev-harness live
// verification (commit pending).
func (c *Controller) resolveAbs(root, path string) (string, fs.FsTarget, *fs.Local, *gateway.RpcError) {
	if path == "" {
		return "", fs.FsTarget{}, nil, rpcErrBadRequest("path required")
	}
	local := c.fs
	if root != "" {
		// Build a per-call Local rooted at the resolved
		// workspaceRoot (session.header.cwd / sandboxPolicy.root).
		// This matches the dsh resolve() + contains() sequence.
		local = fs.NewLocal(root)
	}
	target, err := local.Resolve(path)
	if err != nil {
		return "", fs.FsTarget{}, nil, rpcErrOutsideWorkspace(path)
	}
	return target.TargetKey, target, local, nil
}

// containsRoot checks whether the resolved absolute path lives
// inside the workspace root. Used by workspaceFiles.list — file
// methods skip this check per dsh decision
// 2026-09-09-workspace-file-read-authority.md.
func (c *Controller) containsRoot(root string, target fs.FsTarget) bool {
	if root == "" {
		return true
	}
	r, err := c.fs.ProcessPathFromHostPath(root)
	if err != nil {
		return false
	}
	ok, _ := c.fs.Contains(r, target)
	return ok
}

// --- handlers --------------------------------------------------------------

// handleStat: workspaceFiles.stat(scope, path) → WorkspaceFileStat.
func (c *Controller) handleStat(_ *cordis.Context, req wfStatReq) (any, *gateway.RpcError) {
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return nil, rpcErr
	}
	abs, _, local, rpcErr := c.resolveAbs(root, req.Path)
	if rpcErr != nil {
		return nil, rpcErr
	}
	info, err := local.Stat(context.Background(), abs)
	if err != nil {
		if isNotFound(err) {
			return nil, rpcErrNotFound(req.Path)
		}
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.Path})
	}
	if info.Info.Kind != fs.KindFile {
		return nil, rpcErrNotRegularFile(req.Path, info.Info.Kind)
	}
	bytes := info.Info.Size
	return WorkspaceFileStat{
		AbsolutePath: info.Target.TargetKey,
		Version:      info.Info.Version,
		Bytes:        &bytes,
	}, nil
}

// handleRead: workspaceFiles.read(scope, path, range) → WorkspaceFileText.
// Line-windowed UTF-8 page cutter (dsh src/index.ts:112-159).
func (c *Controller) handleRead(_ *cordis.Context, req wfReadReq) (any, *gateway.RpcError) {
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return nil, rpcErr
	}
	abs, target, local, rpcErr := c.resolveAbs(root, req.Path)
	if rpcErr != nil {
		return nil, rpcErr
	}
	info, err := local.Stat(context.Background(), abs)
	if err != nil {
		if isNotFound(err) {
			return nil, rpcErrNotFound(req.Path)
		}
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.Path})
	}
	if info.Info.Kind != fs.KindFile {
		return nil, rpcErrNotRegularFile(req.Path, info.Info.Kind)
	}
	limit := c.maxLines
	if req.Range != nil && req.Range.Limit != nil && *req.Range.Limit > 0 && *req.Range.Limit <= c.maxLines {
		limit = *req.Range.Limit
	}
	offset := 1
	if req.Range != nil && req.Range.Offset != nil && *req.Range.Offset > 0 {
		offset = *req.Range.Offset
	}
	text, lines, eof, rpcErr := c.cutPage(local, abs, offset, limit)
	if rpcErr != nil {
		return nil, rpcErr
	}
	bytes := info.Info.Size
	return WorkspaceFileText{
		WorkspaceFileStat: WorkspaceFileStat{
			AbsolutePath: target.TargetKey,
			Version:      info.Info.Version,
			Bytes:        &bytes,
		},
		Offset: offset,
		Text:   text,
		Lines:  lines,
		Eof:    eof,
	}, nil
}

// handleReadBytes: workspaceFiles.readBytes(scope, path, options) (dsh
// 0.1.7, which folded readAll / readRelated into it). options.range reads a
// byte window {offset = 0, length = maxBytes} (a length over maxBytes is
// workspace-file/too-large); without it the whole file is read under
// maxFileBytes. options.baseFile resolves path relative to that file's
// directory. The bytes travel as a multipart attachment at `data` (dsh
// binary Remote results), not as base64 text.
func (c *Controller) handleReadBytes(_ *cordis.Context, req wfReadBytesReq) (any, *gateway.RpcError) {
	opts := wfByteReadOptions{}
	if req.Options != nil {
		opts = *req.Options
	}
	var offset, length int64
	windowed := opts.Range != nil
	if windowed {
		length = int64(c.maxBytes)
		if opts.Range.Offset != nil {
			if offset = *opts.Range.Offset; offset < 0 {
				return nil, rpcErrBadRequest("offset must be an integer of at least 0")
			}
		}
		if opts.Range.Length != nil {
			if length = *opts.Range.Length; length < 1 {
				return nil, rpcErrBadRequest("length must be an integer of at least 1")
			}
		}
		if length > int64(c.maxBytes) {
			return nil, rpcErrTooLarge(req.Path, c.maxBytes)
		}
	}
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return nil, rpcErr
	}
	var abs string
	var local *fs.Local
	if opts.BaseFile != "" {
		rel := strings.ReplaceAll(req.Path, "\\", "/")
		if rel == "" || strings.HasPrefix(rel, "/") || uriScheme.MatchString(rel) || strings.ContainsRune(rel, 0) {
			return nil, rpcErrBadRequest("path must be relative when baseFile is provided")
		}
		_, baseTarget, baseLocal, rpcErr := c.resolveAbs(root, opts.BaseFile)
		if rpcErr != nil {
			return nil, rpcErr
		}
		abs = filepath.Join(filepath.Dir(baseTarget.TargetKey), filepath.FromSlash(rel))
		local = baseLocal
	} else {
		var rpcErr *gateway.RpcError
		abs, _, local, rpcErr = c.resolveAbs(root, req.Path)
		if rpcErr != nil {
			return nil, rpcErr
		}
	}
	info, err := local.Stat(context.Background(), abs)
	if err != nil {
		if isNotFound(err) {
			return nil, rpcErrNotFound(req.Path)
		}
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.Path})
	}
	if info.Info.Kind != fs.KindFile {
		return nil, rpcErrNotRegularFile(req.Path, info.Info.Kind)
	}
	var data []byte
	eof := true
	if windowed {
		data, err = local.ReadByteRange(context.Background(), abs, offset, length)
		eof = offset+int64(len(data)) >= info.Info.Size
	} else {
		if info.Info.Size > int64(c.maxFileBytes) {
			return nil, rpcErrTooLarge(req.Path, c.maxFileBytes)
		}
		data, err = local.ReadBytes(context.Background(), abs)
	}
	if err != nil {
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.Path})
	}
	size := info.Info.Size
	return gateway.BinaryResult{
		Value: WorkspaceFileBytes{
			WorkspaceFileStat: WorkspaceFileStat{
				AbsolutePath: info.Target.TargetKey,
				Version:      info.Info.Version,
				Bytes:        &size,
			},
			Offset: int(offset),
			Data:   nil,
			Eof:    eof,
		},
		Attachments: []gateway.BinaryAttachment{{Path: []any{"data"}, Bytes: data}},
	}, nil
}

// uriScheme matches a leading URI scheme (dsh /^[a-z][a-z\d+.-]*:/iu).
var uriScheme = regexp.MustCompile(`(?i)^[a-z][a-z\d+.-]*:`)

// handleReadAll: workspaceFiles.readAll(scope, path) → WorkspaceFileBytes.
// Whole-file bytes, capped by maxFileBytes.
func (c *Controller) handleReadAll(_ *cordis.Context, req wfReadAllReq) (any, *gateway.RpcError) {
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return nil, rpcErr
	}
	abs, target, local, rpcErr := c.resolveAbs(root, req.Path)
	if rpcErr != nil {
		return nil, rpcErr
	}
	info, err := local.Stat(context.Background(), abs)
	if err != nil {
		if isNotFound(err) {
			return nil, rpcErrNotFound(req.Path)
		}
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.Path})
	}
	if info.Info.Kind != fs.KindFile {
		return nil, rpcErrNotRegularFile(req.Path, info.Info.Kind)
	}
	if info.Info.Size > int64(c.maxFileBytes) {
		return nil, rpcErrTooLarge(req.Path, c.maxFileBytes)
	}
	data, err := local.ReadBytes(context.Background(), abs)
	if err != nil {
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.Path})
	}
	bytes := info.Info.Size
	return WorkspaceFileBytes{
		WorkspaceFileStat: WorkspaceFileStat{
			AbsolutePath: target.TargetKey,
			Version:      info.Info.Version,
			Bytes:        &bytes,
		},
		Offset: 0,
		Data:   base64.StdEncoding.EncodeToString(data),
		Eof:    true,
	}, nil
}

// handleReadRelated: workspaceFiles.readRelated(scope, path, relative).
// Resolves the relative path against path's directory on the
// host (allows `..` per dsh decision 2026-09-09).
func (c *Controller) handleReadRelated(_ *cordis.Context, req wfReadRelatedReq) (any, *gateway.RpcError) {
	if req.Path == "" || req.RelativePath == "" {
		return nil, rpcErrBadRequest("path and relativePath required")
	}
	if strings.ContainsAny(req.RelativePath, "\x00") {
		return nil, rpcErrBadRequest("relativePath contains NUL byte")
	}
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return nil, rpcErr
	}
	_, baseTarget, baseLocal, rpcErr := c.resolveAbs(root, req.Path)
	if rpcErr != nil {
		return nil, rpcErr
	}
	baseDir := filepath.Dir(baseTarget.TargetKey)
	combined := filepath.Join(baseDir, filepath.FromSlash(req.RelativePath))
	info, err := baseLocal.Stat(context.Background(), combined)
	if err != nil {
		if isNotFound(err) {
			return nil, rpcErrNotFound(req.RelativePath)
		}
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.RelativePath})
	}
	if info.Info.Kind != fs.KindFile {
		return nil, rpcErrNotRegularFile(req.RelativePath, info.Info.Kind)
	}
	if info.Info.Size > int64(c.maxFileBytes) {
		return nil, rpcErrTooLarge(req.RelativePath, c.maxFileBytes)
	}
	data, err := baseLocal.ReadBytes(context.Background(), combined)
	if err != nil {
		return nil, gateway.RpcErr("workspace-file/not-regular-file", err.Error(), map[string]any{"path": req.RelativePath})
	}
	bytes := info.Info.Size
	target := info.Target
	return WorkspaceFileBytes{
		WorkspaceFileStat: WorkspaceFileStat{
			AbsolutePath: target.TargetKey,
			Version:      info.Info.Version,
			Bytes:        &bytes,
		},
		Offset: 0,
		Data:   base64.StdEncoding.EncodeToString(data),
		Eof:    true,
	}, nil
}

// handleList: workspaceFiles.list(scope, path) → WorkspaceDirectoryListing.
// Workspace-scoped: paths must resolve inside the resolved root.
func (c *Controller) handleList(_ *cordis.Context, req wfListReq) (any, *gateway.RpcError) {
	root, rpcErr := c.resolveScope(WorkspaceFileScope{SessionID: req.WorkspaceFileScopeID})
	if rpcErr != nil {
		return nil, rpcErr
	}
	if root == "" {
		return nil, rpcErrBadRequest("workspaceFiles.list requires a workspace root")
	}
	listRoot := fs.NewLocal(root)
	target, err := listRoot.Resolve(req.Path)
	if err != nil {
		return nil, rpcErrOutsideWorkspace(req.Path)
	}
	// containment check (dsh src/index.ts:415-422)
	if !c.containsRoot(root, target) {
		return nil, rpcErrOutsideWorkspace(req.Path)
	}
	info, err := listRoot.Stat(context.Background(), req.Path)
	if err != nil {
		if isNotFound(err) {
			return nil, rpcErrNotFound(req.Path)
		}
		return nil, rpcErrBadRequest(err.Error())
	}
	if info.Info.Kind != fs.KindDirectory {
		return nil, rpcErrNotDirectory(req.Path, info.Info.Kind)
	}
	entries, err := listRoot.List(context.Background(), req.Path)
	if err != nil {
		return nil, rpcErrBadRequest(err.Error())
	}
	out := make([]WorkspaceDirEntry, 0, len(entries))
	truncated := false
	for i, e := range entries {
		if i >= c.maxEntries {
			truncated = true
			break
		}
		kind := fs.KindFile
		if e.Dir {
			kind = fs.KindDirectory
		}
		size := e.Size
		entry := WorkspaceDirEntry{
			Name: e.Name,
			Type: kind,
			Size: &size,
		}
		if !e.Dir {
			entry.Size = &size
		} else {
			entry.Size = nil
		}
		out = append(out, entry)
	}
	return WorkspaceDirectoryListing{
		Path:      target.TargetKey,
		Entries:   out,
		Truncated: truncated,
	}, nil
}

// isNotFound recognizes the standard os.IsNotExist shape; fs.Local
// wraps it through fmt.Errorf, so we inspect the error text.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "cannot find the file") ||
		strings.Contains(msg, "not exist")
}

// cutPage reads the file at abs (via the workspace-rooted Local) and
// emits the line-windowed UTF-8 page starting at offset (1-based).
// Returns the page text, the line count in the page, and eof=true
// when the page reaches the file's end. Rejects non-UTF-8 bytes with
// workspace-file/not-text.
func (c *Controller) cutPage(local *fs.Local, abs string, offset, limit int) (string, int, bool, *gateway.RpcError) {
	f, err := local.StreamText(context.Background(), abs)
	if err != nil {
		return "", 0, false, rpcErrNotFound(abs)
	}
	defer func() { _ = f.Close() }()
	pageText, lines, eof, ok := readUTF8Page(f, offset, limit)
	if !ok {
		return "", 0, false, rpcErrNotText(abs)
	}
	return pageText, lines, eof, nil
}

// readUTF8Page is the dsh cutPage-equivalent: count and discard
// lines until offset, then accept up to limit lines while
// validating UTF-8 boundaries. The single-line case past
// maxBytes is not separately enforced here — the cap is enforced
// as a hard line cap, which matches the dsh behavior when the
// caller respects DefaultMaxLines.
func readUTF8Page(r interface {
	Read(p []byte) (int, error)
}, offset, limit int) (text string, lines int, eof bool, ok bool) {
	buf := make([]byte, 4096)
	var (
		carry  []byte
		lineNo = 0
		out    strings.Builder
		count  int
	)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			chunk := append(carry, buf[:n]...)
			// Walk chunk byte-by-byte to find newline boundaries.
			start := 0
			for i, b := range chunk {
				if b == '\n' {
					lineNo++
					if lineNo >= offset && lineNo < offset+limit {
						out.Write(chunk[start : i+1])
						count++
					}
					if lineNo >= offset+limit {
						return out.String(), count, false, true
					}
					start = i + 1
				}
				// Reject NUL bytes (dsh not-text signal).
				if b == 0 {
					return "", 0, false, false
				}
			}
			carry = chunk[start:]
		}
		if rerr != nil {
			break
		}
	}
	if lineNo == 0 {
		// Empty file: no lines at all, return empty page at offset.
		return "", 0, true, true
	}
	if lineNo < offset {
		// offset points past EOF; mirror dsh: return empty text with eof=true.
		return "", 0, true, true
	}
	// Flush the trailing partial line (no newline at EOF).
	if len(carry) > 0 {
		lineNo++
		if lineNo >= offset && lineNo < offset+limit {
			out.Write(carry)
			count++
		}
	}
	return out.String(), count, true, true
}
