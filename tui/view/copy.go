package view

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"go-harness/tui/client"
)

// selectHint tells a mouse user how to select text: the TUI keeps mouse
// reporting on (wheel, scrollbar), so plain drags never reach the
// terminal's own selection.
const selectHint = "Shift+drag to select text (Option on macOS) · /copy copies the last response"

// responses groups the assistant's text by prompt: every user row opens
// a new response, and the text blocks that follow it (across tool steps)
// form its reply. Prompts without any text are dropped.
func responses(items []*client.Item) []string {
	var out []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.Join(cur, "\n\n"))
		}
		cur = nil
	}
	for _, it := range items {
		switch it.Kind {
		case client.ItemUser:
			flush()
		case client.ItemAssistant:
			if t := strings.TrimSpace(it.Text); t != "" {
				cur = append(cur, t)
			}
		}
	}
	flush()
	return out
}

// copyResponse runs "/copy [N]": puts the Nth latest response's raw
// markdown on the clipboard.
func (r *Root) copyResponse(line string) {
	n := 1
	if arg := strings.TrimSpace(strings.TrimPrefix(line, "/copy")); arg != "" {
		v, err := strconv.Atoi(arg)
		if err != nil || v < 1 {
			r.hint = "Usage: /copy [N] (N = 1 for the last response)"
			return
		}
		n = v
	}
	var rs []string
	if r.store.Conv != nil {
		rs = responses(r.store.Conv.Items)
	}
	if len(rs) == 0 {
		r.hint = "No response to copy yet"
		return
	}
	if n > len(rs) {
		r.hint = fmt.Sprintf("Only %d response(s) in this session", len(rs))
		return
	}
	text := rs[len(rs)-n]
	if err := r.setClipboard(text); err != nil {
		r.hint = "Copy failed: " + err.Error()
		return
	}
	what := "last response"
	if n > 1 {
		what = fmt.Sprintf("response #%d from the end", n)
	}
	r.hint = fmt.Sprintf("Copied %s (%d chars) to the clipboard", what, len([]rune(text)))
}

// writeClipboard sets the clipboard twice over: OSC 52 through the
// terminal (works over SSH and in most modern terminals), and the native
// clipboard where the platform has one (covers terminals without OSC 52,
// e.g. the Windows 10 console host). It fails only when neither path
// was available.
func (r *Root) writeClipboard(text string) error {
	osc := false
	if r.app != nil {
		if w, ok := r.app.Terminal().(interface{ WriteDirect([]byte) (int, error) }); ok {
			seq := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\a"
			_, err := w.WriteDirect([]byte(seq))
			osc = err == nil
		}
	}
	err := nativeClipboard(text)
	if err == nil || osc {
		return nil
	}
	return err
}
