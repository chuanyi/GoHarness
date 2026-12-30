package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

type childGroupKey struct {
	session string
	turn    int
}
type childExpansion struct{ folded, all, completed bool }
type childHover struct {
	key childGroupKey
	ids []string
}

func childLabel(t turnChild, tasks []turnChild) string {
	name := childName(t.ref)
	id := t.ref.ID
	size := 0
	for _, other := range tasks {
		if other.ref.ID == id || childName(other.ref) != name {
			continue
		}
		n := min(5, len(id))
		for n < len(id) && strings.HasPrefix(other.ref.ID, id[:n]) {
			n++
		}
		size = max(size, n)
	}
	if size > 0 {
		return name + "  ·  " + id[:size]
	}
	return name
}

func (h *childHover) stabilize(key childGroupKey, list []turnChild, hover bool) []turnChild {
	if !hover {
		if h.key == key {
			*h = childHover{}
		}
		return list
	}
	if h.key != key {
		*h = childHover{key: key}
	}
	byID := make(map[string]turnChild, len(list))
	for _, t := range list {
		byID[t.ref.ID] = t
	}
	out := make([]turnChild, 0, len(list))
	for _, id := range h.ids {
		if t, ok := byID[id]; ok {
			out = append(out, t)
			delete(byID, id)
		}
	}
	for _, t := range list {
		if _, ok := byID[t.ref.ID]; ok {
			out = append(out, t)
		}
	}
	h.ids = h.ids[:0]
	for _, t := range out {
		h.ids = append(h.ids, t.ref.ID)
	}
	return out
}

func (a *desktop) inlineChildren(c *ui.Context, conv *client.Conversation, tasks []turnChild) {
	key := childGroupKey{conv.ID, tasks[0].turn}
	th := c.Theme()
	box := ui.Column(c.Key(fmt.Sprintf("agents/%s/%d", key.session, key.turn))).FillWidth().Padding(0, 4, 0, 20)
	hover := box.Hovered()
	list := a.childHover.stabilize(key, a.orderedChildren(tasks, !a.childViews[key].all), hover)
	n := len(list)
	var run, bad, done, unknown int
	for _, t := range list {
		switch t.status {
		case childRunning:
			run++
		case childCompleted:
			done++
		case childUnknown:
			unknown++
		default:
			bad++
		}
	}
	title := fmt.Sprintf(tr("子代理  %d"), n)
	if run > 0 {
		title += fmt.Sprintf(tr("   ·   %d 运行中"), run)
	}
	if bad > 0 {
		title += fmt.Sprintf(tr("   ·   %d 异常"), bad)
	}
	if unknown > 0 {
		title += fmt.Sprintf(tr("   ·   %d 未知"), unknown)
	}
	complete := done == n
	if complete {
		title = fmt.Sprintf(tr("%d 个子代理已完成"), n)
	}
	state, exists := a.childViews[key]
	if !exists || state.completed != complete && !hover {
		state = childExpansion{completed: complete, folded: complete}
		if a.childViews == nil {
			a.childViews = map[childGroupKey]childExpansion{}
		}
		a.childViews[key] = state
	}
	update := func() {
		state.completed = complete
		a.childViews[key] = state
		a.thread.HoldPlace()
		a.holdTurnPlace = true
		c.AnimationFrame()
	}
	box.Children(func() {
		b := sidebarButton(c.Key("head"), title).FillWidth().Height(29).Expanded(!state.folded)
		b.Children(func() {
			ui.Icon(c, childAvatarIcon).Size(15, 15).Shrink(0).TextColor(th.TextMuted)
			ui.Text(c, title).FontSize(13).FontWeight(550).TextColor(th.TextMuted).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").Tooltip(title)
			drawProcessChevron(c, !state.folded)
		})
		if b.Clicked() {
			state.folded = !state.folded
			state.all = false
			update()
			return
		}
		if state.folded {
			return
		}
		limit := min(n, 3)
		if state.all {
			limit = n
		}
		for _, t := range list[:limit] {
			r := t.ref
			name := childLabel(t, list)
			short := strings.TrimPrefix(name, childName(r))
			col, label, icon := th.TextMuted, tr("未知"), "?"
			switch t.status {
			case childRunning:
				col, label, icon = th.Accent, tr("运行中"), "●"
			case childFailed:
				col, label, icon = th.Danger, tr("失败"), "!"
			case childCancelled:
				label, icon = tr("已取消"), "–"
			case childCompleted:
				label, icon = tr("已完成"), "✓"
			}
			row := sidebarButton(c.Key(r.ID), name+" · "+label).FillWidth().Height(31).Padding(0, 8, 0, 28).Tooltip(name)
			row.Children(func() {
				ui.Text(c, icon).Width(12).Shrink(0).FontSize(12).TextColor(col)
				ui.Text(c, childName(r)).MinWidth(0).MaxLines(1).Ellipsis("…").FontSize(13)
				if short != "" {
					ui.Text(c, strings.TrimSpace(short)).FontSize(12).Shrink(0).TextColor(th.TextMuted)
				}
				ui.Spacer(c)
				ui.Text(c, label).FontSize(12).Shrink(0).TextColor(col)
				ui.Icon(c, backIcon).Rotate(180).Size(12, 12).Shrink(0).TextColor(th.TextMuted)
			})
			if row.Clicked() {
				a.openChild(conv, r)
			}
		}
		if n > 3 {
			more := fmt.Sprintf(tr("查看全部 %d 项"), n)
			if state.all {
				more = tr("仅看前三项")
			}
			b := sidebarButton(c.Key("more"), more).FillWidth().Height(27).Padding(0, 8, 0, 48)
			b.Children(func() { ui.Text(c, more).FontSize(12).TextColor(th.TextMuted) })
			if b.Clicked() {
				state.all = !state.all
				update()
			}
		}
	})
}
