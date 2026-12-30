package main

import (
	"strings"
	"testing"

	workspacechanges "go-harness/deliverables/workspace-changes"
	workspacefiles "go-harness/host/typert/controllers/workspace-files-controller"
	"go-harness/tui/client"
)

func TestPreviewVersionCollision(t *testing.T) {
	p := filePreview{body: "65000", version: "same"}
	page := workspacefiles.WorkspaceFileText{Text: p.body}
	page.Version = p.version
	if p.changed(page, p.digest) {
		t.Fatal("unchanged")
	}
	page.Text = "65123"
	if !p.changed(page, p.digest) || p.body != "65000" {
		t.Fatal("same length replacement")
	}
	page.Text = p.body
	if !p.changed(page, [32]byte{1}) {
		t.Fatal("image")
	}
	page.Version = "new"
	if !p.changed(page, p.digest) {
		t.Fatal("another page changed")
	}
}

func TestInspectionSessions(t *testing.T) {
	r := &changeReview{changeKey: changeKey{"one", 7}, card: &changeCard{ready: true}}
	p := &filePreview{offset: 161, path: "main.go", back: inspectorChanges}
	a := desktop{focusID: "one", review: r, preview: p, visiblePreview: p, inspectorTab: inspectorFiles}
	a.saveInspection()
	a.focusID = "two"
	a.preview = &filePreview{path: "other.go", offset: 1}
	a.review = nil
	a.saveInspection()
	a.restoreInspection("one")
	if a.preview != p || a.preview.offset != 161 || a.visiblePreview != nil || a.review != r || a.changeCards[r.changeKey] != r.card {
		t.Fatal("lost review or reading position")
	}
	a.restoreInspection("two")
	if a.review != nil || a.preview.path != "other.go" {
		t.Fatal("session leak")
	}
}

func TestInspectionLine(t *testing.T) {
	d := &workspacechanges.FileDiff{After: true, Hunks: []workspacechanges.Hunk{{NewStart: 62, Lines: []string{" a", " b", " c", "-old", "+new"}}}}
	if firstChangeLine(d) != 65 {
		t.Fatal("wrong new side line")
	}
	d.Coarse = true
	if firstChangeLine(d) != 1 {
		t.Fatal("coarse patch")
	}
	a := desktop{}
	for _, tc := range []struct {
		name, args, path string
		line             int
	}{
		{"str_replace_editor", `{"command":"view","path":"main.go","view_range":[65,68]}`, "main.go", 65},
		{"read", `{"file_path":"other.go","offset":180}`, "other.go", 180},
		{"bash", `{"command":"cat main.go","path":"other.go"}`, "", 0},
		{"write", `{"path":"long.go","content":"` + strings.Repeat("a", 9000) + `"}`, "long.go", 0},
	} {
		row := a.toolProcessMessage(&client.ToolCall{Name: tc.name, Args: tc.args, Status: client.ToolDone}, true)
		if row.path != tc.path || row.line != tc.line {
			t.Errorf("%s: %q %d", tc.name, row.path, row.line)
		}
	}
}
