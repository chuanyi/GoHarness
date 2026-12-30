package view

import "time"

// Console title, Claude Code style: a half-moon that flips every second
// while the attached session runs a turn, an eight-spoked asterisk while
// it idles.
const titleName = "Go Harness"

var titleRunGlyphs = [2]string{"◐", "◑"}

const titleIdleGlyph = "✳"

// titleFor is the console title for the session state; elapsed is the
// time since the current turn started.
func titleFor(running bool, elapsed time.Duration) string {
	if !running {
		return titleIdleGlyph + " " + titleName
	}
	return titleRunGlyphs[int(elapsed/time.Second)%2] + " " + titleName
}

// titleState tracks what the console title shows so it is only written
// when it changes (once a second while running, never while idle).
type titleState struct {
	last     string
	running  bool
	runStart time.Time
}

// next returns the title for now and whether it differs from the last
// one returned. Each turn starts on the first half-moon.
func (t *titleState) next(running bool, now time.Time) (string, bool) {
	if running && !t.running {
		t.runStart = now
	}
	t.running = running
	title := titleFor(running, now.Sub(t.runStart))
	if title == t.last {
		return title, false
	}
	t.last = title
	return title, true
}

// updateTitle follows the attached (root) session, not a subagent being
// viewed, so the title stays "running" until the main turn ends.
func (r *Root) updateTitle() {
	c := r.store.Conv
	title, changed := r.title.next(c != nil && c.Running, time.Now())
	if changed {
		r.setTitle(title)
	}
}

// writeTitle sets the console title with OSC 0 through the terminal's raw
// writer. It runs on the UI loop, so it never interleaves with a frame.
func (r *Root) writeTitle(title string) {
	if r.app == nil {
		return
	}
	if w, ok := r.app.Terminal().(interface{ WriteDirect([]byte) (int, error) }); ok {
		_, _ = w.WriteDirect([]byte("\x1b]0;" + title + "\a"))
	}
}
