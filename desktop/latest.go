package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

// A reading baseline lives only while away from the end. The cursor
// covers immutable messages. Only unfinished blocks can grow in place.
type latestContent struct {
	ready, added bool
	cursor       int64
	open         map[string]int
}

func (s *latestContent) observe(conv *client.Conversation, atEnd bool) {
	if atEnd {
		*s = latestContent{}
		return
	}
	if s.added || s.ready && conv.Cursor <= s.cursor {
		return
	}
	next := latestContent{ready: true, cursor: conv.Cursor}
	// Earlier pages live in desktop.history, outside this follow window.
	for _, it := range conv.Items {
		live := strings.HasPrefix(it.Key, "l")
		seq, _ := transcriptEventSeq(it.Key)
		var size int
		mutable := live
		switch it.Kind {
		case client.ItemAssistant, client.ItemThinking:
			size = len(strings.TrimRight(it.Text, " \r\n\t"))
		case client.ItemTool:
			if it.Tool == nil {
				continue
			}
			// The title becomes visible once; an actual result is a
			// second change even though the item key stays the same.
			if it.Tool.Name != "" {
				size = 1
			}
			if it.Tool.Status == client.ToolDone || it.Tool.Status == client.ToolFailed {
				size = 2
			} else {
				mutable = true
			}
		case client.ItemNotice:
			if !strings.HasPrefix(it.Text, "[agent-message] ") {
				continue
			}
			size = len(it.Text)
		case client.ItemChanges, client.ItemDeliverables, client.ItemError:
			size = 1
		case client.ItemCommand:
			size = len(it.Detail)
			mutable = size == 0
		default:
			continue
		}
		if mutable {
			if next.open == nil {
				next.open = make(map[string]int)
			}
			next.open[it.Key] = size
		}
		if !s.ready || size == 0 {
			continue
		}
		before, known := s.open[it.Key]
		if !live && seq > s.cursor && !known && len(s.open) != 0 {
			// assistant/message commits the blocks previously seen as lT.S.I.
			_, index, _ := strings.Cut(it.Key, ".")
			before = s.open[fmt.Sprintf("l%d.%d.%s", it.Turn, it.Step, index)]
		}
		if (known || live || seq > s.cursor) && size > before {
			*s = latestContent{added: true}
			return
		}
	}
	*s = next
}

var jumpDownIcon = lineIcon("M12 5v14m-6-6 6 6 6-6")

func (a *desktop) jumpLatest(c *ui.Context, available float32) {
	t := c.Theme()
	gutter := (available - messageWidth) / 2
	const pillWidth = 104
	compact := gutter < pillWidth+12+16 // text clearance and scrollbar clearance
	label := tr("回到最新")
	width := float32(34)
	if a.latest.added {
		label = tr("有新内容，回到最新")
		if !compact {
			width = pillWidth
		}
	}
	b := ui.ButtonBase(c.Key("jump latest")).Absolute().Right(max(16, gutter-12-width)).Bottom(10).KeepFocus().
		Size(width, 34).Radius(17).Gap(6).Border(1, t.Border).Background(t.Background).TextColor(t.Text).
		Shadow(0, 2, 7, 0, ui.RGBA(0, 0, 0, 0.12)).Label(label).Tooltip(label)
	switch {
	case b.Pressed():
		b.Background(workbenchColors(c).selected)
	case b.Hovered():
		b.Background(t.SurfaceHover).BorderColor(t.TextMuted)
	}
	if a.latest.added {
		accent := workbenchColors(c).accent
		if t.Dark {
			accent = accent.Mix(t.Text, 0.4)
		}
		b.TextColor(accent)
	}
	if b.Focused() {
		b.Border(2, t.Accent)
	}
	b.Children(func() {
		ui.Icon(c, jumpDownIcon).Size(18, 18)
		if a.latest.added && compact {
			ui.Box(c).Absolute().Right(1).Top(1).Size(9, 9).Radius(5).Background(t.Accent).Border(1, t.Background)
		} else if a.latest.added {
			ui.Text(c, tr("有新内容")).FontSize(13).FontWeight(550).SingleLine()
		}
	})
	if b.Clicked() {
		a.restoreAnchor = ""
		a.thread.ScrollToEnd()
	}
}
