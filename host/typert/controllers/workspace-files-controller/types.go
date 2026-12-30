package workspacefilescontroller

// WorkspaceFileScope mirrors dsh WorkspaceFileScope: a SessionId
// (resolved on the server to a workspace root) plus an optional
// explicit workspaceRoot override. When WorkspaceRoot is set, it
// wins over every other fallback.
type WorkspaceFileScope struct {
	SessionID     string `json:"sessionId"`
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
}

// WorkspaceFileStat mirrors dsh WorkspaceFileStat: the canonical
// host path, an opaque version token, and (for regular files) the
// byte size. Files larger than the requester's page still carry
// the size so the Client can size its preview.
type WorkspaceFileStat struct {
	AbsolutePath string `json:"absolutePath"`
	Version      string `json:"version"`
	Bytes        *int64 `json:"bytes,omitempty"`
}

// WorkspaceFileText mirrors dsh WorkspaceFileText: a Stat plus a
// line-lineed UTF-8 window (offset is 1-based). `lines` is the count
// of newline-terminated rows actually returned; `eof` is true when
// the page reaches the end of the file.
type WorkspaceFileText struct {
	WorkspaceFileStat
	Offset int    `json:"offset"`
	Text   string `json:"text"`
	Lines  int    `json:"lines"`
	Eof    bool   `json:"eof"`
}

// WorkspaceFileBytes mirrors dsh WorkspaceFileBytes: a Stat plus a
// 0-based byte window. `data` is base64-encoded so the wire shape
// stays JSON-safe (dsh uses ArrayBuffer on the Client side).
type WorkspaceFileBytes struct {
	WorkspaceFileStat
	Offset int `json:"offset"`
	// Data is base64 text for the legacy readAll / readRelated methods and
	// null in readBytes, whose bytes travel as a multipart attachment.
	Data any  `json:"data"`
	Eof  bool `json:"eof"`
}

// WorkspaceDirectoryListing mirrors dsh WorkspaceDirectoryListing:
// one workspace-scoped directory listing. `truncated` is true when
// the cap (DefaultMaxEntries) was reached and the rest were
// dropped.
type WorkspaceDirectoryListing struct {
	Path      string              `json:"path"`
	Entries   []WorkspaceDirEntry `json:"entries"`
	Truncated bool                `json:"truncated"`
}

// WorkspaceDirEntry mirrors dsh WorkspaceDirEntry: one row of a
// workspace-scoped listing. Size is only set for regular files.
type WorkspaceDirEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "file" | "directory" | "symlink" | "other"
	Size *int64 `json:"size,omitempty"`
}

// WorkspaceFileChange is the union {absolutePath, version} | {absolutePath, absent:true}
// (dsh WorkspaceFileChange). The Go representation uses a pointer
// for Absent so the JSON encoder can omit it in the present case
// (dsh omits absent when version is set).
type WorkspaceFileChange struct {
	AbsolutePath string `json:"absolutePath"`
	Version      string `json:"version,omitempty"`
	Absent       *bool  `json:"absent,omitempty"`
}

// WorkspaceFileWatchFrame is one frame of the workspaceFiles/changes
// stream. Kind is "ready" (baseline) or "change" (delta).
type WorkspaceFileWatchFrame struct {
	Kind   string               `json:"kind"` // "ready" | "change"
	Change *WorkspaceFileChange `json:"change,omitempty"`
}
