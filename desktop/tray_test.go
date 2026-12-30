package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go-harness/tui/client"
)

func TestInstanceHome(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if instanceHome(".") != instanceHome(root) || instanceHome("other") == instanceHome(root) {
		t.Fatal("instance should follow the absolute data directory")
	}
	if runtime.GOOS == "windows" && instanceHome(strings.ToUpper(root)) != instanceHome(root) {
		t.Fatal("drive and path case must not split Windows instances")
	}
	if err := os.Symlink(root, filepath.Join(root, "alias")); err == nil && instanceHome("alias") != instanceHome(root) {
		t.Fatal("alias did not resolve to the same instance")
	}
}

type trayTestWindow struct{ visible, minimized, focused bool }

func (w *trayTestWindow) IsVisible() bool   { return w.visible }
func (w *trayTestWindow) IsMinimized() bool { return w.minimized }
func (w *trayTestWindow) Show()             { w.visible = true }
func (w *trayTestWindow) Restore()          { w.minimized = false }
func (w *trayTestWindow) Focus()            { w.focused = w.visible && !w.minimized }
func (w *trayTestWindow) Hide()             { w.visible, w.focused = false, false }

func TestTrayToggleAndRelaunch(t *testing.T) {
	w := &trayTestWindow{}
	toggleWorkbench(w)
	if !w.focused {
		t.Fatal("did not reveal and focus")
	}
	showWorkbench(w)
	if !w.focused {
		t.Fatal("relaunch hid a visible window")
	}
	toggleWorkbench(w)
	if w.visible {
		t.Fatal("did not hide")
	}
	w.visible, w.minimized = true, true
	toggleWorkbench(w)
	if !w.focused {
		t.Fatal("did not restore minimized window before focusing")
	}
}

func TestTrayNewChatGuard(t *testing.T) {
	a := newDesktop("", "")
	if a.canStartTrayChat() {
		t.Fatal("chat before startup")
	}
	a.store = &client.Store{}
	if !a.canStartTrayChat() {
		t.Fatal("chat unavailable after startup")
	}
	for _, flag := range []*bool{&a.creating, &a.closed, &a.renameOpen} {
		*flag = true
		if a.canStartTrayChat() {
			t.Fatal("chat must respect dialogs and lifecycle")
		}
		*flag = false
	}
}
