// Package directorypickerbrowse provides the host-side "browse" backend
// for the dsh directory-picker seam: one-level directory listing +
// child-directory creation over the local filesystem via Go stdlib.
//
// Dsh shape (web-frontend/packages/host/directory-picker/src/index.ts + the
// dsh-host-directory-picker-browse implementation, line-by-line port):
//
//   - Wire methods (registered by this package on the typert gateway):
//     directoryPicker.list          → one-level listing of an absolute path
//     (defaults to user home)
//     directoryPicker.createDirectory → mkdir under an absolute parent
//
//   - Capability kind is "browse" (no native OS chooser — works headless).
//     The capability object's `kind` discriminator lets the wire layer
//     refuse a `pick` call with directory-picker/unavailable when only the
//     browse backend is mounted. (This package only registers list /
//     createDirectory; `pick` is intentionally absent.)
//
//   - Closed failure vocabulary over the wire (mirrored 1:1 from
//     web-frontend/packages/api/workspace-controller/src/directory-picker.ts):
//     directory-picker/unreadable         — list: path missing / not a
//     directory / not fully qualified
//     directory-picker/exists             — createDirectory: EEXIST
//     directory-picker/create-failed      — createDirectory: any other
//     failure, or invalid name
//     directory-picker/unavailable        — verb the composition cannot
//     serve (e.g. pick on browse)
//
//   - Fully-qualified fence: POSIX → posix.IsAbsolute; Windows →
//     win32.IsAbsolute AND drive-qualified (`C:\…`) or complete UNC
//     (`\\server\share\…`). Drive-less rooted forms (`\foo`, `/foo`) and
//     incomplete UNC prefixes (`\\`, `\\server`) pass IsAbsolute yet
//     rebase against process cwd / current drive — rejected.
//
//   - Truncation bound: maxEntries (default 1000) caps the materialized
//     level; deeper children stay on disk. dsh dsh-host-directory-picker-
//     browse computes the bound via a streaming window insertion so memory
//     stays O(maxEntries) regardless of children count; this port uses
//     os.ReadDir + sort for clarity (a future streaming swap is contained).
//
// Aligned with dsh @deepseek-ai/dsh-host-directory-picker-browse.
package directorypickerbrowse
