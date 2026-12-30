package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

type turnGroupKey struct {
	session, reply string
}

type turnGroup struct {
	key        turnGroupKey
	first, end int // raw transcript indexes, with end excluded
	replySeq   int64
	anchor     string
	operations int
	timing     client.TurnTiming
}

func (g *turnGroup) isReply(item *client.Item) bool {
	if item.Kind != client.ItemAssistant {
		return false
	}
	seq, durable := transcriptEventSeq(item.Key)
	return durable && seq == g.replySeq
}

func (g *turnGroup) hides(item *client.Item) bool {
	return !item.Compaction && item.Kind != client.ItemUser && !isTurnResult(item) && !g.isReply(item)
}

func isTurnResult(item *client.Item) bool {
	return item.Kind == client.ItemChanges || item.Kind == client.ItemDeliverables
}

type transcriptRow struct {
	children []turnChild
	item     *client.Item
	group    *turnGroup
}

func (r transcriptRow) key() string {
	if r.group != nil {
		return "turn:" + r.group.key.reply
	}
	return r.item.Key
}

func (r transcriptRow) isProcess() bool {
	return r.group != nil || isProcessMessage(r.item)
}

type transcriptDisplay struct {
	conv     *client.Conversation
	revision uint64
	rows     []transcriptRow
}

// An older page can contain turn/start while turn/end belongs to the
// snapshot or a newer page. Read the available boundaries independently.
func mergeTurnTiming(older, newer client.TurnTiming) client.TurnTiming {
	if newer.Started != 0 || newer.StartSeq != 0 {
		older.Started, older.StartSeq = newer.Started, newer.StartSeq
	}
	if newer.Ended != 0 || newer.Completed {
		older.Ended, older.Completed = newer.Ended, newer.Completed
	}
	return older
}

func transcriptEventSeq(key string) (int64, bool) {
	if !strings.HasPrefix(key, "e") {
		return 0, false
	}
	seq, _, ok := strings.Cut(key[1:], ".")
	n, err := strconv.ParseInt(seq, 10, 64)
	return n, ok && err == nil
}

func (a *desktop) transcriptRows(conv *client.Conversation) []transcriptRow {
	if a.threadDisplay.conv == conv && a.threadDisplay.revision == conv.Revision() {
		return a.threadDisplay.rows
	}
	count := len(a.history) + len(conv.Items)
	groups := make(map[int]*turnGroup)
	seen := make(map[int]bool)
	for i := count - 1; i >= 0; i-- {
		item := a.threadItem(conv, i)
		if item.Kind != client.ItemAssistant || item.Streaming || item.Turn <= 0 || seen[item.Turn] {
			continue
		}
		replySeq, durable := transcriptEventSeq(item.Key)
		if !durable {
			continue
		}
		seen[item.Turn] = true
		timing := mergeTurnTiming(a.historyTiming[item.Turn], conv.TurnTimings[item.Turn])
		if !timing.Completed {
			continue
		}
		group := &turnGroup{key: turnGroupKey{conv.ID, item.Key}, first: i, end: i + 1, replySeq: replySeq, timing: timing}
		hasResult := false
		for group.first > 0 {
			previous := a.threadItem(conv, group.first-1)
			if previous.Turn > 0 && previous.Turn != item.Turn {
				break
			}
			seq, durable := transcriptEventSeq(previous.Key)
			if previous.Turn == 0 && (!durable || timing.Started == 0 || seq < timing.StartSeq) {
				break
			}
			group.first--
			hasResult = hasResult || isTurnResult(previous)
			if group.hides(previous) {
				group.anchor = previous.Key
				if previous.Kind == client.ItemTool && previous.Tool != nil {
					group.operations++
				}
			}
		}
		if group.anchor != "" || hasResult {
			for a.threadItem(conv, group.first).Kind == client.ItemUser {
				group.first++
			}
			groups[group.first] = group
		}
		i = group.first
	}

	rows := make([]transcriptRow, 0, count)
	for i := 0; i < count; i++ {
		group := groups[i]
		if group == nil {
			rows = append(rows, transcriptRow{item: a.threadItem(conv, i)})
			continue
		}
		// Initial context notices may precede the prompt. Keep them in
		// the process without moving later user steering ahead of tools.
		leadingEnd := group.first
		for ; leadingEnd < group.end; leadingEnd++ {
			item := a.threadItem(conv, leadingEnd)
			if item.Kind == client.ItemUser {
				rows = append(rows, transcriptRow{item: item})
			} else if item.Kind != client.ItemNotice || item.Compaction {
				break
			}
		}
		if group.anchor != "" {
			rows = append(rows, transcriptRow{group: group})
		}
		open := a.expandedTurns[group.key]
		for j := group.first; j < group.end; j++ {
			item := a.threadItem(conv, j)
			if item.Compaction || (item.Kind == client.ItemUser && j >= leadingEnd) || (open && group.hides(item)) {
				rows = append(rows, transcriptRow{item: item})
			}
		}
		// A final assistant event can contain multiple text blocks.
		for j := group.first; j < group.end; j++ {
			item := a.threadItem(conv, j)
			if group.isReply(item) {
				rows = append(rows, transcriptRow{item: item})
			}
		}
		for j := group.first; j < group.end; j++ {
			item := a.threadItem(conv, j)
			if isTurnResult(item) {
				rows = append(rows, transcriptRow{item: item})
			}
		}
		i = group.end - 1
	}
	a.assignChildren(conv, rows)
	a.threadDisplay = transcriptDisplay{conv: conv, revision: conv.Revision(), rows: rows}
	return rows
}

func turnDurationLabel(timing client.TurnTiming) string {
	if timing.Started <= 0 || timing.Ended < timing.Started {
		return tr("查看本轮过程")
	}
	seconds := (timing.Ended - timing.Started) / 1000
	if seconds < 60 {
		return fmt.Sprintf(tr("用时 %d 秒"), seconds)
	}
	return fmt.Sprintf(tr("用时 %d 分 %d 秒"), seconds/60, seconds%60)
}

func (g *turnGroup) title() string {
	label := turnDurationLabel(g.timing)
	if g.operations > 0 {
		return fmt.Sprintf(tr("%s · %d 次操作"), label, g.operations)
	}
	return label
}

func (a *desktop) renderTurnGroup(c *ui.Context, group *turnGroup) {
	title := group.title()
	t := c.Theme()
	open := a.expandedTurns[group.key]
	button := ui.ButtonBase(c).Label(title).Expanded(open).Height(28).FillWidth().Padding(0, 7).Gap(7).
		AlignItems(ui.Center).Justify(ui.Start).Radius(6)
	if button.Hovered() {
		button.Background(t.SurfaceHover)
	}
	if button.Clicked() {
		if open {
			delete(a.expandedTurns, group.key)
		} else {
			a.expandedTurns[group.key] = true
		}
		a.threadDisplay = transcriptDisplay{}
		a.thread.HoldPlace()
		a.holdTurnPlace = true
		c.AnimationFrame()
	}
	button.Children(func() {
		ui.Icon(c, scheduleIcon).Size(14, 14).Shrink(0).TextColor(t.TextMuted)
		ui.Text(c, title).FontSize(13).TextColor(t.TextMuted).Grow(1)
		drawProcessChevron(c, open)
	})
}
