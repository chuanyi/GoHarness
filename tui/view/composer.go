package view

import (
	"strings"
	"time"

	tui "github.com/grindlemire/go-tui"
)

// pasteGap: an Enter arriving this soon after a typed rune is part of a
// paste burst (go-tui has no bracketed paste), so it inserts a newline
// instead of submitting.
const pasteGap = 8 * time.Millisecond

// Composer is the prompt editor. It owns an unmounted TextArea so the
// root's single key router decides every key (a mounted, focused
// TextArea would claim Esc / Enter before any other handler), and it
// drives the hardware cursor so IME candidate windows land at the caret.
type Composer struct {
	text     *tui.State[string]
	ta       *tui.TextArea
	el       *tui.Element
	width    int
	widthFn  func() int
	onSubmit func(string)

	history  []string
	histPos  int    // len(history) = editing the draft
	draft    string // text being edited before history browsing
	lastRune time.Time
}

func newComposer(onSubmit func(string), widthFn func() int) *Composer {
	c := &Composer{text: tui.NewState(""), onSubmit: onSubmit, widthFn: widthFn}
	c.rebuild(widthFn())
	return c
}

func (c *Composer) rebuild(width int) {
	saved := c.text.Get()
	c.ta = tui.NewTextArea(
		tui.WithTextAreaValue(c.text),
		tui.WithTextAreaWidth(width),
		tui.WithTextAreaMaxHeight(10),
		tui.WithTextAreaVirtualCursor(false),
	)
	c.width = width
	c.ta.Focus()
	if saved != "" {
		c.ta.SetText(saved)
	}
}

// BindApp wires the editor state to the app.
func (c *Composer) BindApp(app *tui.App) {
	c.text.BindApp(app)
	c.ta.BindApp(app)
}

// Text is the current draft.
func (c *Composer) Text() string { return c.text.Get() }

// SetText replaces the draft (cursor at end).
func (c *Composer) SetText(s string) { c.ta.SetText(s) }

// Clear empties the draft.
func (c *Composer) Clear() { c.ta.Clear() }

// Render implements tui.Component. The editor follows the frame width
// (a resize rebuilds the TextArea, keeping the draft and its binding).
func (c *Composer) Render(app *tui.App) *tui.Element {
	if w := c.widthFn(); w != c.width {
		c.rebuild(w)
		if app != nil {
			c.ta.BindApp(app)
		}
	}
	c.el = c.ta.Render(app)
	return c.el
}

// PlaceCursor moves the terminal's hardware cursor to the caret.
func (c *Composer) PlaceCursor(term tui.Terminal) {
	if c.el == nil {
		return
	}
	cr := c.el.ContentRect()
	row, col := c.ta.CursorDisplayPos()
	term.SetCursor(cr.X+col, cr.Y+row)
	term.ShowCursor()
}

// HandleKey edits the draft. Returns true when consumed.
func (c *Composer) HandleKey(ke tui.KeyEvent) bool {
	switch {
	case ke.Key == tui.KeyEnter && ke.Mod == 0:
		text := c.text.Get()
		switch {
		case time.Since(c.lastRune) < pasteGap:
			c.newline()
		case strings.HasSuffix(text, "\\"):
			// Claude Code: a trailing backslash continues the line.
			c.ta.SetText(strings.TrimSuffix(text, "\\"))
			c.newline()
		default:
			c.submit(text)
		}
		return true
	case ke.Key == tui.KeyEnter: // Shift/Alt+Enter (Kitty) — newline
		c.newline()
		return true
	case isCtrl(ke, 'j'):
		c.newline()
		return true
	case ke.Key == tui.KeyUp && c.onFirstRow():
		c.historyStep(-1)
		return true
	case ke.Key == tui.KeyDown && c.onLastRow() && c.histPos < len(c.history):
		c.historyStep(1)
		return true
	case isCtrl(ke, 'u'):
		c.ta.Clear()
		return true
	}
	if ke.Key == tui.KeyRune && ke.Mod&(tui.ModCtrl|tui.ModAlt) == 0 {
		c.lastRune = time.Now()
	}
	return c.ta.HandleEvent(ke)
}

func (c *Composer) newline() {
	c.ta.HandleEvent(tui.KeyEvent{Key: tui.KeyRune, Rune: 'j', Mod: tui.ModCtrl})
}

func (c *Composer) submit(text string) {
	trimmed := strings.TrimSpace(text)
	if trimmed != "" && strings.Fields(trimmed)[0] != "/connect" && (len(c.history) == 0 || c.history[len(c.history)-1] != trimmed) {
		c.history = append(c.history, trimmed)
	}
	c.histPos = len(c.history)
	c.draft = ""
	c.ta.Clear()
	if c.onSubmit != nil {
		c.onSubmit(trimmed)
	}
}

func (c *Composer) onFirstRow() bool {
	row, _ := c.ta.CursorDisplayPos()
	return row == 0
}

func (c *Composer) onLastRow() bool {
	row, _ := c.ta.CursorDisplayPos()
	return row >= c.ta.Height()-1
}

// historyStep browses submitted prompts (Up = older).
func (c *Composer) historyStep(delta int) {
	if len(c.history) == 0 {
		return
	}
	if c.histPos == len(c.history) {
		c.draft = c.text.Get()
	}
	next := c.histPos + delta
	if next < 0 {
		next = 0
	}
	if next > len(c.history) {
		next = len(c.history)
	}
	c.histPos = next
	if next == len(c.history) {
		c.ta.SetText(c.draft)
		return
	}
	c.ta.SetText(c.history[next])
}
