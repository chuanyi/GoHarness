package main

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	workspacefiles "go-harness/host/typert/controllers/workspace-files-controller"
)

// Keep the server's order within each group. Do this once per listing, off the UI thread.
func sortDirectory(entries []workspacefiles.WorkspaceDirEntry) {
	slices.SortStableFunc(entries, func(a, b workspacefiles.WorkspaceDirEntry) int {
		if (a.Type == "directory") == (b.Type == "directory") {
			return 0
		}
		if a.Type == "directory" {
			return -1
		}
		return 1
	})
}

func directoryButton(c *ui.Context, entry workspacefiles.WorkspaceDirEntry) bool {
	label := entry.Name
	if entry.Type == "directory" {
		label += "/"
	}
	disabled := entry.Type != "directory" && entry.Type != "file"
	b := sidebarButton(c, label).FillWidth().Height(30).Padding(0, 8).Radius(6).
		Gap(9).Disabled(disabled).Tooltip(label)
	if !disabled && b.Pressed() {
		b.Background(workbenchColors(c).selected)
	}
	b.Children(func() {
		ui.Image(c, entryIcon(entry)).Size(18, 18).Shrink(0)
		ui.Text(c, entry.Name).Grow(1).MinWidth(0).MaxLines(1).TruncateMiddle().FontSize(13)
	})
	return b.Clicked()
}

func entryIcon(entry workspacefiles.WorkspaceDirEntry) *ui.SVG {
	if entry.Type == "directory" {
		return directoryIcon
	}
	if entry.Type != "file" {
		return documentIcon
	}
	switch strings.ToLower(filepath.Ext(entry.Name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".ico", ".svg", ".avif":
		return pictureIcon
	case ".toml", ".json", ".jsonc", ".yml", ".yaml", ".xml", ".ini", ".cfg", ".env", ".mod", ".sum", ".lock":
		return configIcon
	case ".sh", ".bash", ".zsh", ".bat", ".cmd", ".ps1":
		return scriptIcon
	case ".zip", ".7z", ".rar", ".gz", ".tar", ".xz", ".bz2", ".zst":
		return archiveIcon
	}
	if isMarkdownFile(entry.Name) {
		return markdownIcon
	}
	if editor.LanguageFor(entry.Name) != nil {
		return sourceIcon
	}
	return documentIcon
}

var (
	upDirectoryIcon = lineIcon("M5 11l7-7 7 7M12 4v16")
	directoryIcon   = workbenchSVG(`<g stroke="none">
 <path fill="#cf8823" d="M1 5a2 2 0 0 1 2-2h6l3 3h9a2 2 0 0 1 2 2v11a2 2 0 0 1-2 2H3a2 2 0 0 1-2-2z"/>
 <rect fill="#fff3d0" x="3" y="7" width="18" height="7" rx="1"/>
 <rect fill="#f7be4d" x="1" y="9" width="22" height="12" rx="2"/>
 </g>`)
	documentIcon = sheetIcon("#687995", "M8 12h8m-8 4h6")
	sourceIcon   = sheetIcon("#217bbe", "M9 11l-3 3 3 3m6-6 3 3-3 3m-2-7-2 8")
	configIcon   = sheetIcon("#926332", "M8 12h8m-8 5h8m-6-7v4m4 1v4")
	scriptIcon   = sheetIcon("#47559a", "M7 11l3 3-3 3m5 0h5")
	archiveIcon  = sheetIcon("#976c24", "M11 3h2m-2 3h2m-2 3h2m-2 3h2m-3 3h4v3h-4z")
	markdownIcon = sheetIcon("#5254b6", "M7 17v-6l3 4 3-4v6m3-6v6m-2-2 2 2 2-2")
	pictureIcon  = sheetIcon("#208371", "M6 18l4-5 3 3 2-2 3 4H6M15 11h.1")
)

func sheetIcon(color, glyph string) *ui.SVG {
	return workbenchSVG(`<g stroke="` + color + `"><path fill="#fafbff" d="M4 4a2 2 0 0 1 2-2h8l6 6v12a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2z"/><path fill="` + color + `" d="M14 2v6h6Z"/><path d="` + glyph + `"/></g>`)
}
