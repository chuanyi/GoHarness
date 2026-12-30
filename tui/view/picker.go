package view

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// pickerItem is one selectable row.
type pickerItem struct {
	Label string
	Desc  string
	pick  func()
}

// picker is a modal list that replaces the composer (/resume, rewind,
// /agents). Typing filters the rows.
type picker struct {
	title  string
	prompt string
	items  []pickerItem
	sel    int
	filter []rune
}

const pickerWindow = 10

func (p *picker) visible() []pickerItem {
	q := strings.ToLower(string(p.filter))
	if q == "" {
		return p.items
	}
	var out []pickerItem
	for _, it := range p.items {
		if strings.Contains(strings.ToLower(it.Label+" "+it.Desc), q) {
			out = append(out, it)
		}
	}
	return out
}

// dialog renders the picker with the shared dialog panel.
func (p *picker) dialog() dialog {
	rows := p.visible()
	if p.sel >= len(rows) {
		p.sel = max(0, len(rows)-1)
	}
	start := 0
	if p.sel >= pickerWindow {
		start = p.sel - pickerWindow + 1
	}
	d := dialog{Title: p.title, Prompt: p.prompt, Footer: "↑/↓ select · enter open · type to filter · esc cancel"}
	if len(p.filter) > 0 {
		d.Prompt = p.prompt + "  filter: " + string(p.filter)
	}
	for i := start; i < len(rows) && i < start+pickerWindow; i++ {
		d.Choices = append(d.Choices, choice{Label: rows[i].Label, Desc: rows[i].Desc, Cursor: i == p.sel})
	}
	if len(rows) == 0 {
		d.Body = []line{dimLine("(nothing to show)")}
	}
	if extra := len(rows) - (start + pickerWindow); extra > 0 {
		d.Footer = fmt.Sprintf("… %d more · ", extra) + d.Footer
	}
	return d
}

// key handles one key; returns false when the picker should close.
func (p *picker) key(ke tui.KeyEvent) (keepOpen bool) {
	rows := p.visible()
	switch {
	case ke.Key == tui.KeyEscape:
		return false
	case ke.Key == tui.KeyUp:
		if p.sel > 0 {
			p.sel--
		}
	case ke.Key == tui.KeyDown, ke.Key == tui.KeyTab:
		if p.sel < len(rows)-1 {
			p.sel++
		}
	case ke.Key == tui.KeyEnter:
		if p.sel < len(rows) && rows[p.sel].pick != nil {
			rows[p.sel].pick()
		}
		return false
	case ke.Key == tui.KeyBackspace:
		if n := len(p.filter); n > 0 {
			p.filter = p.filter[:n-1]
			p.sel = 0
		}
	case ke.Key == tui.KeyRune && ke.Mod&(tui.ModCtrl|tui.ModAlt) == 0:
		p.filter = append(p.filter, ke.Rune)
		p.sel = 0
	}
	return true
}

func ago(ms int64) string {
	d := time.Since(time.UnixMilli(ms))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// openResume lists sessions (newest first) and attaches the pick.
func (r *Root) openResume() {
	r.store.ListSessions(func(err error) {
		if err != nil {
			return
		}
		p := &picker{title: "Resume a session", prompt: "Pick a conversation to continue:"}
		for _, s := range r.store.Sessions {
			id := s.SessionID
			title := firstNonEmpty(s.SessionTitle(), "(untitled)")
			desc := ago(s.UpdatedAt)
			if s.Cwd != "" {
				desc += " · " + filepath.Base(s.Cwd)
			}
			if s.Running {
				desc += " · running"
			}
			if r.store.Conv != nil && id == r.store.Conv.ID {
				desc += " · current"
			}
			p.items = append(p.items, pickerItem{Label: truncate(oneLine(title), 70), Desc: desc, pick: func() { r.attach(id) }})
		}
		r.picker = p
	})
}

// attach switches the main view to another session.
func (r *Root) attach(id string) {
	r.viewChild = ""
	r.md = newMDCache()
	if err := r.store.Attach(id); err != nil {
		r.store.Status = "resume: " + err.Error()
	}
	r.sticky.Set(true)
	r.followBottom()
}

// openRewind lists earlier prompts; picking one forks the session just
// before that turn and puts the prompt back in the composer.
func (r *Root) openRewind() {
	c := r.store.Conv
	if c == nil {
		return
	}
	p := &picker{title: "Rewind", prompt: "Restore the conversation to before:"}
	for i := len(c.Items) - 1; i >= 0; i-- {
		it := c.Items[i]
		if it.Kind != client.ItemUser || it.ForkAt < 0 {
			continue
		}
		text, at := it.Text, it.ForkAt
		p.items = append(p.items, pickerItem{Label: truncate(oneLine(text), 80), pick: func() {
			r.md = newMDCache()
			r.store.Fork(at, func(err error) {
				if err == nil {
					r.composer.SetText(text)
				}
			})
		}})
	}
	if len(p.items) == 0 {
		r.hint = "Nothing to rewind to yet"
		return
	}
	r.picker = p
}

// openAgents lists the session's subagents; picking one shows its
// transcript.
func (r *Root) openAgents() {
	c := r.store.Conv
	if c == nil || len(c.Children) == 0 {
		r.hint = "No subagents in this session"
		return
	}
	p := &picker{title: "Subagents", prompt: "Open a subagent's transcript:"}
	for _, ref := range c.Children {
		id := ref.ID
		desc := "idle"
		if child := r.store.Child(id); child != nil {
			uses, _, _ := child.Stats()
			state := "done"
			if child.Running {
				state = "running"
			}
			desc = fmt.Sprintf("%s · %s", state, plural(uses, "tool use"))
		}
		p.items = append(p.items, pickerItem{Label: firstNonEmpty(ref.Label, id), Desc: desc, pick: func() {
			r.viewChild = id
			r.sticky.Set(true)
			r.followBottom()
		}})
	}
	r.picker = p
}

// confirm opens a Yes/No picker.
func (r *Root) confirm(title, question string, yes func()) {
	r.picker = &picker{title: title, prompt: question, items: []pickerItem{
		{Label: "Yes", pick: yes},
		{Label: "No"},
	}}
}

// openModels lists switchable models; picking one switches the session.
func (r *Root) openModels() {
	r.store.LoadModels(func(err error) {
		if err != nil {
			r.hint = "模型目录加载失败，可用 /connect 手填模型 ID"
			return
		}
		cur := r.store.DefaultModel.Provider + "/" + r.store.DefaultModel.Model
		if c := r.store.Conv; c != nil && c.Model.Model != "" {
			cur = c.Model.Provider + "/" + c.Model.Model
		}
		p := &picker{title: "Select model", prompt: "选择会更新当前会话和共享默认，其他独立会话不变"}
		p.items = append(p.items, pickerItem{Label: "连接模型 /connect", pick: r.openConnect})
		if c := r.store.Conv; c != nil && c.ModelOverride.Model != "" {
			p.items = append(p.items, pickerItem{Label: "恢复使用共享默认", Desc: r.store.DefaultModel.Label(), pick: func() { r.store.SelectModel("", "") }})
		}
		offset := len(p.items)
		for i, m := range r.store.Models {
			m := m
			label := firstNonEmpty(m.Name, m.ID)
			desc := m.Provider + "/" + m.ID
			if m.Description != "" {
				desc += " · " + m.Description
			}
			if m.Provider+"/"+m.ID == cur {
				label += " ✓"
				p.sel = i + offset
			}
			p.items = append(p.items, pickerItem{Label: label, Desc: desc, pick: func() { r.store.SelectModel(m.Provider, m.ID) }})
		}
		r.picker = p
	})
}

// openReminders lists scheduled reminders; picking one offers deletion.
func (r *Root) openReminders() {
	if len(r.store.Reminders) == 0 {
		r.hint = "No scheduled reminders in this session"
		return
	}
	p := &picker{title: "Scheduled reminders", prompt: "Pick a reminder to delete:"}
	for _, rem := range r.store.Reminders {
		rem := rem
		p.items = append(p.items, pickerItem{Label: rem.Title, Desc: reminderWhen(rem) + " · " + truncate(oneLine(rem.Prompt), 50), pick: func() {
			r.confirm("Delete reminder", "Delete “"+rem.Title+"”?", func() { r.store.DeleteReminder(rem.ID) })
		}})
	}
	r.picker = p
}

func reminderWhen(rem client.Reminder) string {
	next := ""
	if t, err := time.Parse(time.RFC3339, rem.ScheduledAt); err == nil {
		next = "next " + t.Local().Format("01-02 15:04")
	}
	if rem.EverySeconds > 0 {
		every := time.Duration(rem.EverySeconds) * time.Second
		return strings.TrimSpace("every " + every.String() + " · " + next)
	}
	return firstNonEmpty(next, rem.Kind)
}

// openJobs lists background jobs; picking a running one offers to stop it.
func (r *Root) openJobs() {
	if len(r.store.Jobs) == 0 {
		r.hint = "No background tasks"
		return
	}
	p := &picker{title: "Background tasks", prompt: "Pick a running task to stop:"}
	for _, j := range r.store.Jobs {
		j := j
		desc := j.Kind + " · " + j.Status
		if j.Progress != "" {
			desc += " · " + j.Progress
		}
		item := pickerItem{Label: firstNonEmpty(j.Label, j.ID), Desc: desc}
		if j.Status == "running" {
			item.pick = func() {
				r.confirm("Stop task", "Stop “"+item.Label+"”?", func() { r.store.KillJob(j.ID) })
			}
		}
		p.items = append(p.items, item)
	}
	r.picker = p
}
