package view

import (
	"regexp"
	"strings"

	tui "github.com/grindlemire/go-tui"
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;:?]*[A-Za-z]`)

// plain renders a view at width and strips ANSI styling, trailing spaces
// included, so tests can assert on the visible text.
func plain(v tui.Viewable, width int) string {
	out := ansiRE.ReplaceAllString(tui.Sprint(v, tui.WithPrintWidth(width)), "")
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return strings.Join(lines, "\n")
}

func keyRune(r rune) tui.KeyEvent { return tui.KeyEvent{Key: tui.KeyRune, Rune: r} }

func keyEnter() tui.KeyEvent { return tui.KeyEvent{Key: tui.KeyEnter} }
