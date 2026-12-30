package main

import (
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
)

// A create request gets its ID in the Store callback. Cancellation drops the
// pointer, so completion can never re-arm a request the user abandoned.
type composerRequest struct {
	id         string
	fromSearch bool
}

type composerPosition struct {
	text, path    string
	anchor, caret int
}

// Only sidebar navigation opts in. Startup, retry and child return also use attach.
func (a *desktop) navigateSession(id, path string) {
	a.attach(id, path)
	if a.focusID == id && a.store.FollowError == nil && !a.creating {
		a.pendingComposer = &composerRequest{id: id}
	}
}

func (a *desktop) forgetComposer(id string) {
	delete(a.submissionErrors, id)
	delete(a.positions, id)
	if r := a.pendingComposer; r != nil && r.id == id {
		a.pendingComposer = nil
	}
}

// Check before rendering navigation, so the press that starts a new request
// only cancels the previous one.
func (a *desktop) cancelComposerOnInteraction(c *ui.Context, root ui.Element) {
	if a.pendingComposer == nil {
		return
	}
	if root.PressedInside() || c.KeyDown(ui.KeyTab) || !c.WindowActive() || (c.FocusTakesText() && !a.pendingComposer.fromSearch) ||
		a.modalOpen() || a.searchFocus || a.shellFocus || a.shellInputFocused || a.child != nil || a.closed || a.store.FollowError != nil {
		a.pendingComposer = nil
	}
}

func (a *desktop) restoreComposer(c *ui.Context, id string, input ui.Element) {
	if id != a.focusID || a.closed {
		return
	}
	if r := a.pendingComposer; r != nil && r.id == id {
		a.pendingComposer = nil
		if !a.modalOpen() && !a.shellFocus && !a.shellInputFocused && (!c.FocusTakesText() || r.fromSearch) && c.WindowActive() && !input.Composing() {
			pos, ok := a.positions[id]
			if !ok || pos.text != a.input {
				end := utf8.RuneCountInString(a.input)
				pos = composerPosition{anchor: end, caret: end}
			}
			input.Focus().SetTextSelection(pos.anchor, pos.caret)
		}
	}
	// Never save indices into an uncommitted IME preview.
	if input.Focused() && !input.Composing() && !a.projectPrefs[pathKey(a.focusPath)].Hidden {
		if a.positions == nil {
			a.positions = make(map[string]composerPosition)
		}
		anchor, caret := input.TextAnchorCaret()
		a.positions[id] = composerPosition{a.input, a.focusPath, anchor, caret}
	}
}
