package main

import "github.com/egoist/mygo/ui"

// Only the composer and the two search fields opt in during a build.
// Leave other text editors (including question answers) alone.
func (a *desktop) shortcutEditor(e ui.Element) {
	if e.Focused() && !e.Composing() {
		a.editorShortcuts = true
	}
}

func (a *desktop) workbenchShortcuts(c *ui.Context) {
	if a.menuOpen || a.modalOpen() || a.closed || a.shellFocus || a.shellComposing || a.references.open || a.slash.open {
		return
	}
	if !a.shellInputFocused && c.FocusTakesText() && !a.editorShortcuts {
		return
	}
	bind := func(key ui.Key, run func()) {
		c.OnWindowShortcut(ui.Ctrl, key, func() {
			if !c.ShortcutRepeated() && !a.modalOpen() {
				run()
			}
		})
	}
	if a.canToggleTerminal() {
		bind(ui.KeyBackquote, a.toggleTerminal)
	}
	// Leave all other chords to the PTY, including readline movement.
	if a.shellInputFocused {
		return
	}
	bind(ui.KeyB, a.toggleSidebar)
	if a.store != nil {
		if !a.creating {
			bind(ui.KeyN, a.newChat)
		}
		bind(ui.KeyComma, a.openSystemSettings)
	}
}

func (a *desktop) newChat()       { a.create(a.newChatPath()) }
func (a *desktop) toggleSidebar() { a.sidebar = !a.sidebar }

func (a *desktop) canToggleTerminal() bool {
	conv := a.conversation()
	return a.child == nil && conv != nil && conv.Header.ID != "" && a.canUseInspectorTab(inspectorShell)
}

func (a *desktop) toggleTerminal() {
	if a.inspector && a.activeInspectorTab() == inspectorShell {
		a.closeInspector()
		return
	}
	a.showTerminal()
}

func (a *desktop) showTerminal() {
	a.showInspector(inspectorShell)
	a.ensureShell(a.focusID)
}
