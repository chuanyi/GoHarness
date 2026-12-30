package workspacechanges

// ChangedFile is one file a turn changed, with line counts from git or from
// the whole-file captures around its file-tool edits (dsh
// WorkspaceChangedFile).
type ChangedFile struct {
	// ToolVerified means a successful file-tool chain matches both snapshot
	// endpoints. False (including older records) makes no claim of authorship.
	ToolVerified bool `json:"toolVerified,omitempty"`
	// Path is relative to the Session working directory, or an absolute
	// Host path outside it.
	Path string `json:"path"`
	// Status is added, deleted, modified, renamed or empty if unknown.
	// OldDisplay is for presentation only. SameContent requires identical blob IDs.
	Status      string `json:"status,omitempty"`
	OldDisplay  string `json:"oldDisplay,omitempty"`
	SameContent bool   `json:"sameContent,omitempty"`
	// Display is the slash-separated sort key and label.
	Display   string `json:"display"`
	Added     int    `json:"added"`
	Deleted   int    `json:"deleted"`
	Binary    bool   `json:"binary,omitempty"`
	Oversized bool   `json:"oversized,omitempty"`
}

// Snapshot holds the git tree ids of the turn-start and turn-end snapshots.
type Snapshot struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

// Summary is the files one top-level turn changed, kept on the Host until
// its Session is disposed (dsh WorkspaceChangesSummary).
type Summary struct {
	Turn int `json:"turn"`
	// Cwd is the working directory Path values are relative to.
	Cwd string `json:"cwd"`
	// Files are in Display order, capped at maxFiles.
	Files []ChangedFile `json:"files"`
	// Total, Added, and Deleted include files omitted by the cap.
	Total    int       `json:"total"`
	Added    int       `json:"added"`
	Deleted  int       `json:"deleted"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
}

// FileDiff is the comparison of one listed file's turn-start and turn-end
// contents (dsh WorkspaceFileDiff): kind "text" carries before / after /
// hunks / coarse; "binary" and "oversized" carry only path and display.
type FileDiff struct {
	Kind    string
	Path    string
	Display string
	Before  bool
	After   bool
	Hunks   []Hunk
	Coarse  bool
}

// Wire is the dsh union shape of the comparison.
func (d FileDiff) Wire() map[string]any {
	out := map[string]any{"kind": d.Kind, "path": d.Path, "display": d.Display}
	if d.Kind == "text" {
		hunks := d.Hunks
		if hunks == nil {
			hunks = []Hunk{}
		}
		out["before"], out["after"], out["hunks"], out["coarse"] = d.Before, d.After, hunks, d.Coarse
	}
	return out
}
