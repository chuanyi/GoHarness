package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func contextHint(used, window int) (headline, amount, remaining string) {
	switch {
	case used <= 0 && window <= 0:
		return tr("占用未知"), tr("等待模型请求数据"), ""
	case used <= 0:
		return tr("占用未知"), fmt.Sprintf(tr("配置窗口 %d tokens"), window), tr("等待新的用量数据")
	case window <= 0:
		return tr("配置窗口未知"), fmt.Sprintf(tr("估算已用 %d tokens"), used), ""
	}
	percent := float64(used) / float64(window) * 100
	label := fmt.Sprintf("%.0f%%", percent)
	switch {
	case percent < 1:
		label = "<1%"
	case used < window && percent > 99:
		label = ">99%"
	case used > window:
		return tr("估算已超出配置窗口"), fmt.Sprintf("%d / %d tokens", used, window), tr("约剩余 0 tokens")
	}
	remaining = fmt.Sprintf(tr("按配置约剩余 %d tokens"), window-used)
	if window-used == 1 {
		remaining = tr("按配置约剩余 1 token")
	}
	return tr("估算已用 ") + label, fmt.Sprintf("%d / %d tokens", used, window), remaining
}

func (a *desktop) contextMeter(c *ui.Context, card ui.Element, conv *client.Conversation) {
	used, window := contextValues(conv)
	title, amount, left := contextHint(used, window)
	t := c.Theme()
	meter := ui.Box(c).Size(26, 32).Shrink(0).Label(tr("上下文窗口")).Description(strings.TrimSpace(title + " " + amount + " " + left)).Center()
	if used > 0 && window > 0 {
		ratio := min(1, float64(used)/float64(window))
		meter.Role(ui.RoleMeter).Range(0, 1, ratio).Draw(func(p *ui.Painter, r ui.Rect) {
			var ring ui.Path
			ring.Circle(r.X+r.W/2, r.Y+r.H/2, 8)
			p.StrokePath(&ring, 2.6, t.TextMuted.Alpha(.24))
			// Circle starts at three o'clock. Start the indicator at twelve.
			end := .75 + float32(ratio)
			p.StrokePath(ring.Trim(.75, min(1, end)), 2.6, t.TextMuted)
			if end > 1 {
				p.StrokePath(ring.Trim(0, end-1), 2.6, t.TextMuted)
			}
		})
	} else {
		meter.Role(ui.RoleImage).Children(func() { ui.Text(c, "?").FontSize(14).FontWeight(600).TextColor(t.TextMuted) })
	}
	if !meter.Hovered() || a.modalOpen() || a.references.open || a.slash.open {
		return
	}
	ui.Overlay(c, func() {
		ui.Column(c).AttachTo(card, ui.AnchorTopEnd, ui.AnchorBottomEnd).Margin(0, 0, 8, 0).
			PassThrough().Padding(12, 15).Gap(5).Radius(11).Background(t.Background).Border(1, t.Border).
			Shadow(0, 3, 14, 0, ui.RGBA(0, 0, 0, .14)).Children(func() {
			ui.Text(c, tr("上下文窗口")).FontWeight(650).FontSize(14)
			ui.Text(c, title).FontSize(13)
			small(c, amount)
			if left != "" {
				small(c, left)
			}
		})
	})
}
