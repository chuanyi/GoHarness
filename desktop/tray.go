package main

import (
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"runtime"

	"github.com/egoist/mygo"
)

//go:embed assets/goharness-agent.png
var trayIcon []byte

func instanceHome(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return pathKey(dir)
}

func lockDesktop(dir string) bool {
	// Resolve junctions even on first launch. OwnHome handles any directory
	// errors and still arbitrates access with the TUI and other hosts.
	_ = os.MkdirAll(dir, 0700)
	// MyGo hashes the app name for its socket. Scope only that name to the
	// data directory; keep the display name independent of private paths.
	mygo.App.SetName("Go Harness\n" + instanceHome(dir))
	defer mygo.App.SetName("Go Harness")
	return mygo.App.RequestSingleInstanceLock()
}

type workbenchWindow interface {
	IsVisible() bool
	IsMinimized() bool
	Show()
	Restore()
	Focus()
	Hide()
}

func showWorkbench(w workbenchWindow) {
	if !w.IsVisible() {
		w.Show()
	}
	if w.IsMinimized() {
		w.Restore()
	}
	w.Focus()
}

func toggleWorkbench(w workbenchWindow) {
	if w.IsVisible() && !w.IsMinimized() {
		w.Hide()
	} else {
		showWorkbench(w)
	}
}

func (a *desktop) installTray() {
	tray, err := mygo.NewTray(mygo.TrayOptions{ID: "goharness.desktop", Icon: trayIcon, ToolTip: "GoHarness"})
	if err != nil {
		// Without a way back, leave the normal window close behavior intact.
		log.Printf("tray unavailable: %v", err)
		return
	}
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) { tray.Destroy() })
	a.win.OnClose(func(e *mygo.CloseEvent) {
		// OnBeforeQuit marks the desktop closed before MyGo closes windows.
		if !a.closed {
			e.PreventDefault()
			a.win.Hide()
		}
	})
	tray.OnClick(func() { toggleWorkbench(a.win) })
	if runtime.GOOS == "linux" {
		// AppIndicator needs a persistent menu, even before first activation.
		tray.SetMenu(a.trayMenu(true))
		off := mygo.App.OnLocaleChanged(func(string) { tray.SetMenu(a.trayMenu(true)) })
		mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { off() })
		return
	}
	tray.OnRightClick(func() {
		// Windows opens the current menu after the callback. On macOS leave
		// the status item menu-free between clicks so left clicks reach us.
		tray.SetMenu(a.trayMenu(false))
		if runtime.GOOS == "darwin" {
			tray.PopUpMenu()
			tray.SetMenu(nil)
		}
	})
}

func (a *desktop) canStartTrayChat() bool {
	return !a.closed && a.store != nil && !a.creating && !a.modalOpen()
}

func (a *desktop) trayMenu(persistent bool) *mygo.Menu {
	label := tr("显示主窗口")
	if persistent {
		label = tr("显示 / 隐藏主窗口")
	} else if a.win.IsVisible() && !a.win.IsMinimized() {
		label = tr("隐藏主窗口")
	}
	return mygo.NewMenu([]*mygo.MenuItem{
		{Label: label, Click: func(*mygo.MenuItem, *mygo.Window) { toggleWorkbench(a.win) }},
		{Label: tr("新建会话"), Disabled: !persistent && !a.canStartTrayChat(), Click: func(*mygo.MenuItem, *mygo.Window) {
			showWorkbench(a.win)
			if a.canStartTrayChat() {
				a.newChat()
				a.win.Invalidate()
			}
		}},
		mygo.Separator(),
		{Label: tr("退出 GoHarness"), Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
	})
}
