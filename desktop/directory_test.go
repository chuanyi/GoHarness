package main

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	workspacefiles "go-harness/host/typert/controllers/workspace-files-controller"
)

func TestDirectoryOrderAndIcons(t *testing.T) {
	entries := []workspacefiles.WorkspaceDirEntry{
		{Name: "data.json", Type: "file"}, {Name: "docs.md", Type: "directory"},
		{Name: "image.PNG", Type: "file"}, {Name: "src", Type: "directory"},
		{Name: "main.go", Type: "file"}, {Name: "README.MD", Type: "file"},
		{Name: "run.ps1", Type: "file"}, {Name: "server.zip", Type: "file"},
		{Name: "symlink.go", Type: "symlink"},
	}
	sortDirectory(entries)
	for i, want := range []string{"docs.md", "src", "data.json", "image.PNG", "main.go", "README.MD", "run.ps1", "server.zip", "symlink.go"} {
		if entries[i].Name != want {
			t.Fatalf("entry %d = %s, want %s", i, entries[i].Name, want)
		}
	}
	for i, want := range []*ui.SVG{directoryIcon, directoryIcon, configIcon, pictureIcon, sourceIcon, markdownIcon, scriptIcon, archiveIcon, documentIcon} {
		if entryIcon(entries[i]) != want {
			t.Errorf("wrong icon for %s", entries[i].Name)
		}
	}
}

func TestDirectoryButtonNarrow(t *testing.T) {
	long := strings.Repeat("long文件-", 15) + "end.go"
	rows := []workspacefiles.WorkspaceDirEntry{{Name: "docs", Type: "directory"}, {Name: long, Type: "file"}, {Name: "link", Type: "symlink"}}
	choice := ""
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			for _, row := range rows {
				if directoryButton(c.Key(row.Name), row) {
					choice = row.Name
				}
			}
		})
	}, 220, 160)
	for i, name := range []string{"docs/", long, "link"} {
		r, ok := tt.Find(name)
		if !ok || r.H != 30 || r.Y != float32(i*30) || r.W > 220 {
			t.Fatalf("narrow row %q, found=%t at %v", name, ok, r)
		}
	}
	if err := tt.Click("docs/"); err != nil || choice != "docs" {
		t.Fatalf("folder click: %v, choice=%s", err, choice)
	}
	if err := tt.Click(long); err != nil || choice != long {
		t.Fatalf("file click: %v, choice=%s", err, choice)
	}
	_ = tt.Click("link")
	if choice != long {
		t.Fatal("unsupported entries should stay disabled")
	}
}
