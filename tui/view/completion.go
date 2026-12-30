package view

import (
	"sort"
	"strings"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// completion is one row of the composer's suggestion menu.
type completion struct {
	Label  string
	Desc   string
	Insert string // replacement for the whole draft
	Submit bool   // Enter runs it right away (a command without input)
}

// localCommands are handled by the TUI itself (merged with the host's
// commands.list catalog in the menu).
var localCommands = []struct {
	Name, Desc string
	Arg        bool
}{
	{"help", "Show help and keyboard shortcuts", false},
	{"clear", "Start a new session (clears the screen)", false},
	{"resume", "Resume a previous session", false},
	{"rewind", "Restore the conversation to an earlier prompt", false},
	{"agents", "Open a subagent's transcript", false},
	{"rename", "Rename this session", true},
	{"copy", "Copy the last response to the clipboard (/copy N: Nth latest)", false},
	{"connect", "连接模型并设为共享默认（本地，Ctrl+G）", false},
	{"model", "选择当前会话模型并更新共享默认，其他独立会话不变", false},
	{"schedule", "List or delete scheduled reminders", false},
	{"jobs", "List or stop background tasks", false},
	{"exit", "Exit go-harness", false},
}

const maxCompletions = 10

// completions lists suggestions for the current draft: slash commands
// while typing the command word, @-file references while typing an
// @token at the end of the draft.
func (r *Root) completions() []completion {
	text := r.composer.Text()
	if text == "" || text == r.compDismissed {
		return nil
	}
	if strings.HasPrefix(text, "/") && !strings.ContainsAny(text, " \n") {
		return r.commandCompletions(strings.TrimPrefix(text, "/"))
	}
	if at := strings.LastIndexAny(text, " \n"); true {
		token := text[at+1:]
		if strings.HasPrefix(token, "@") {
			return r.fileCompletions(text[:at+1], strings.TrimPrefix(token, "@"))
		}
	}
	return nil
}

func (r *Root) commandCompletions(prefix string) []completion {
	var out []completion
	seen := map[string]bool{}
	for _, c := range localCommands {
		if strings.HasPrefix(c.Name, prefix) {
			insert := "/" + c.Name
			if c.Arg {
				insert += " "
			}
			out = append(out, completion{Label: "/" + c.Name, Desc: c.Desc, Insert: insert, Submit: !c.Arg})
			seen[c.Name] = true
		}
	}
	host := append([]client.CommandInfo(nil), r.store.Commands...)
	sort.Slice(host, func(i, j int) bool { return host[i].Name < host[j].Name })
	for _, info := range host {
		if seen[info.Name] || !strings.HasPrefix(info.Name, prefix) {
			continue
		}
		c := completion{Label: "/" + info.Name, Desc: info.Description, Insert: "/" + info.Name, Submit: info.Input == nil}
		if info.Input != nil {
			c.Insert += " "
			c.Label += " " + info.Input.Hint
		}
		out = append(out, c)
	}
	if len(out) > maxCompletions {
		out = out[:maxCompletions]
	}
	// An exact, fully typed command needs no menu.
	if len(out) == 1 && out[0].Insert == "/"+prefix {
		return nil
	}
	return out
}

func (r *Root) fileCompletions(head, query string) []completion {
	cands, _ := r.store.Files(query)
	var out []completion
	for _, c := range cands {
		label := c.Path
		if c.Kind == "directory" && !strings.HasSuffix(label, "/") {
			label += "/"
		}
		out = append(out, completion{Label: "@" + label, Insert: head + "@" + label + " "})
		if len(out) == maxCompletions {
			break
		}
	}
	return out
}

// handleCompletionKey drives the menu when it is open. Returns true when
// the key was consumed.
func (r *Root) handleCompletionKey(ke tui.KeyEvent) bool {
	items := r.completions()
	if len(items) == 0 {
		r.compSel = 0
		return false
	}
	if r.compSel >= len(items) {
		r.compSel = len(items) - 1
	}
	switch {
	case ke.Key == tui.KeyUp:
		r.compSel = (r.compSel - 1 + len(items)) % len(items)
	case ke.Key == tui.KeyDown:
		r.compSel = (r.compSel + 1) % len(items)
	case ke.Key == tui.KeyTab && ke.Mod == 0:
		r.acceptCompletion(items[r.compSel], false)
	case ke.Key == tui.KeyEnter && ke.Mod == 0:
		r.acceptCompletion(items[r.compSel], true)
	case ke.Key == tui.KeyEscape:
		r.compDismissed = r.composer.Text()
	default:
		return false
	}
	return true
}

func (r *Root) acceptCompletion(c completion, enter bool) {
	r.compSel = 0
	if enter && c.Submit {
		r.composer.Clear()
		r.submit(c.Insert)
		return
	}
	r.composer.SetText(c.Insert)
}

// menuRows renders the open menu (selected row highlighted).
func (r *Root) menuRows() []line {
	items := r.completions()
	out := make([]line, 0, len(items))
	for i, c := range items {
		text := c.Label
		if c.Desc != "" {
			text = padRight(c.Label, 24) + "  " + c.Desc
		}
		st := styleDim()
		if i == r.compSel {
			st = styleAccent()
		}
		out = append(out, line{Text: text, Style: st})
	}
	return out
}

func padRight(s string, n int) string {
	w := 0
	for _, r := range s {
		w += tui.RuneWidth(r)
	}
	if w >= n {
		return s
	}
	return s + strings.Repeat(" ", n-w)
}
