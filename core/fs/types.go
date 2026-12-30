// Package fs is the Go port of @deepseek-ai/dsh-fs + dsh-fs-local +
// dsh-tool-fs + dsh-tool-str-replace-editor (Phase 2c consolidation;
// v0.1.5-rc.2 parity additions in this file): the abstract FileSystem
// (ctx service "fs"), a local workspace-rooted implementation, and the
// file tools read / write / edit / list_dir.
//
// Types in this file match dsh @deepseek-ai/dsh-fs/src/types.ts so
// the fs-observation-policy gate and the workspaceFiles Remote layer
// can carry the same shapes across the wire boundary.
package fs

// FsTarget names one filesystem entry (dsh FsTarget).
type FsTarget struct {
	TargetKey   string `json:"targetKey"`   // canonical key (absolute path on local)
	DisplayPath string `json:"displayPath"` // shown to the user (relative to workspace)
}

// FsVersion is the opaque version token attached to one observed read
// (dsh FsVersion). Go uses a string; the producer (Local.Stat) encodes
// "<mtime-ns>:<size>" so a same-second overwrite of identical-length
// content still changes the version.
type FsVersion = string

// FsInfo is one file's stat facts (dsh FsInfo).
type FsInfo struct {
	Version FsVersion `json:"version"`
	Size    int64     `json:"size"`
	Kind    string    `json:"kind"` // "file" | "directory" | "symlink" | "other"
}

// FsPathInfo pairs a target with its stat facts (dsh FsPathInfo).
type FsPathInfo struct {
	Target FsTarget `json:"target"`
	Info   FsInfo   `json:"info"`
}

// FsObservation is the observed-state cache value (dsh FsObservation).
// A read records present + version; a stat of a known-missing path
// records absent; a write records the new present.
type FsObservation struct {
	Kind    string    `json:"kind"`              // "present" | "absent"
	Version FsVersion `json:"version,omitempty"` // required when kind == "present"
}

// FsWriteIntent is the result of the fs/write-intent waterfall
// (dsh FsWriteIntent). createIfAbsent signals "the policy has no
// observation, write only if the target does not exist"; replaceIfVersion
// signals "the policy observed present at version V, the provider must
// reject unless stat still shows V".
type FsWriteIntent struct {
	Kind    string    `json:"kind"`              // "createIfAbsent" | "replaceIfVersion"
	Version FsVersion `json:"version,omitempty"` // required when kind == "replaceIfVersion"
}

// FsDirEntry is one row of a directory listing (dsh FsDirEntry).
type FsDirEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "file" | "directory" | "symlink" | "other"
	Size *int64 `json:"size,omitempty"`
}

// FsError carries one dsh FsError (HarnessError-shaped). Code is the
// wire token (FS_NOT_OBSERVED, FS_STALE_VERSION, FS_NOT_FOUND,
// FS_NOT_REGULAR_FILE, FS_NOT_DIRECTORY); Details serializes into the
// RPC error.details envelope.
type FsError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *FsError) Error() string {
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

// FsErrorCode constants (dsh FsErrorCode union).
const (
	CodeFsNotObserved    = "FS_NOT_OBSERVED"
	CodeFsStaleVersion   = "FS_STALE_VERSION"
	CodeFsNotFound       = "FS_NOT_FOUND"
	CodeFsNotRegularFile = "FS_NOT_REGULAR_FILE"
	CodeFsNotDirectory   = "FS_NOT_DIRECTORY"
	CodeFsTooLarge       = "FS_TOO_LARGE"
)

// Workspace-file wire error codes (dsh RemoteErrorDetailsMap for the
// workspace-files controller; surfaced via fs.code proxy so the
// controllers package never imports this constant set twice).
const (
	CodeWorkspaceFileNotFound       = "workspace-file/not-found"
	CodeWorkspaceFileOutsideWS      = "workspace-file/outside-workspace"
	CodeWorkspaceFileTooLarge       = "workspace-file/too-large"
	CodeWorkspaceFileNotText        = "workspace-file/not-text"
	CodeWorkspaceFileNotRegularFile = "workspace-file/not-regular-file"
	CodeWorkspaceFileNotDirectory   = "workspace-file/not-directory"
)

// Kind constants (dsh FsInfo["kind"] and FsDirEntry["type"]).
const (
	KindFile      = "file"
	KindDirectory = "directory"
	KindSymlink   = "symlink"
	KindOther     = "other"
)

// Intent kind constants (dsh FsWriteIntent["kind"]).
const (
	IntentCreateIfAbsent   = "createIfAbsent"
	IntentReplaceIfVersion = "replaceIfVersion"
)

// Observation kind constants (dsh FsObservation["kind"]).
const (
	ObservationPresent = "present"
	ObservationAbsent  = "absent"
)

// AsRpcError converts one FsError into the typert-gateway RPC envelope.
// Used by workspace-files-controller (and any other consumer) to keep
// error.code / details byte-for-byte aligned with dsh.
func (e *FsError) AsRpcError() (code, message string, details map[string]any) {
	return e.Code, e.Message, e.Details
}

// errFs wraps a code + details into FsError.
func errFs(code, msg string, details map[string]any) *FsError {
	if details == nil {
		details = map[string]any{}
	}
	return &FsError{Code: code, Message: msg, Details: details}
}
