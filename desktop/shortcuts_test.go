package main

import (
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestWorkbenchShortcuts(t *testing.T) {
	a, _, _ := focusDesktop(t)
	a.focusPath = t.TempDir()
	path := a.focusPath
	var draft string
	tt := ui.NewTester(func(c *ui.Context) {
		a.editorShortcuts, a.menuOpen = false, false
		ui.Column(c).Children(func() {
			ui.PopoverMenuButton(c, "文件", func(m *ui.Menu) { a.windowMenu(m, "文件") })
			e := ui.TextInput(c, &draft).Label("草稿")
			a.shortcutEditor(e)
		})
		a.workbenchShortcuts(c)
	}, 500, 400)
	start := a.sidebar
	check := func(want bool) {
		t.Helper()
		if a.sidebar != want || a.creating {
			t.Fatalf("sidebar=%v creating=%v", a.sidebar, a.creating)
		}
	}
	if err := tt.Click("文件"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Ctrl, ui.KeyB)
	tt.Key(ui.Ctrl, ui.KeyN)
	check(start)
	tt.Key(0, ui.KeyEscape)
	if err := tt.Click("草稿"); err != nil {
		t.Fatal(err)
	}
	tt.Type("keep")
	tt.Key(ui.Ctrl, ui.KeyB)
	check(!start)
	tt.KeyRepeat(ui.Ctrl, ui.KeyB)
	tt.Key(ui.Ctrl|ui.Shift, ui.KeyB)
	check(!start)
	tt.Compose("ni", 2)
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyB)
	tt.Key(ui.Ctrl, ui.KeyN)
	check(!start)
	tt.Compose("", 0)
	for _, flag := range []*bool{&a.about, &a.shellInputFocused, &a.shellFocus, &a.slash.open, &a.references.open} {
		*flag = true
		tt.Frame()
		tt.Key(ui.Ctrl, ui.KeyB)
		tt.Key(ui.Ctrl, ui.KeyN)
		check(!start)
		*flag = false
	}
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyN)
	finishCreation(t, a)
	if a.focusID != "A" || a.focusPath != path || draft != "keep" {
		t.Fatalf("id=%q cwd=%q draft=%q", a.focusID, a.focusPath, draft)
	}
}

type shortcutTransport struct{ focusTransport }

func (shortcutTransport) Has(method string) bool { return method == "terminal/create" }

func TestWorkbenchTerminalAndSettings(t *testing.T) {
	a, _, _ := focusDesktop(t)
	a.win = &mygo.Window{}
	a.store.Close()
	a.store = client.NewStore(shortcutTransport{}, a.cwd)
	var draft string
	tt := ui.NewTester(func(c *ui.Context) {
		a.editorShortcuts = false
		a.shortcutEditor(ui.TextInput(c, &draft).Label("draft"))
		a.workbenchShortcuts(c)
	}, 500, 200)
	tt.Key(ui.Ctrl, ui.KeyBackquote)
	if a.inspector {
		t.Fatal("welcome opened terminal")
	}
	a.create(a.cwd)
	finishCreation(t, a)
	a.store.Conv.Header.ID = a.focusID
	shell := &desktopShell{}
	a.shells = map[string]*desktopShell{a.focusID: shell}
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyBackquote)
	if !a.inspector || a.activeInspectorTab() != inspectorShell {
		t.Fatal("terminal did not open")
	}
	a.shellInputFocused = true
	tt.Frame()
	tt.Key(ui.Ctrl, ui.KeyComma)
	if a.systemSettings != nil {
		t.Fatal("settings stole terminal key")
	}
	tt.Key(ui.Ctrl, ui.KeyBackquote)
	if a.inspector || a.shells[a.focusID] != shell {
		t.Fatal("hide must retain shell")
	}
	if err := tt.Click("draft"); err != nil {
		t.Fatal(err)
	}
	tt.Type("before")
	tt.Key(ui.Ctrl, ui.KeyComma)
	if !a.modalOpen() || a.systemSettings == nil || draft != "before" {
		t.Fatal("settings from editor")
	}
}
