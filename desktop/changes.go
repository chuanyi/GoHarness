package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	workspacechanges "go-harness/deliverables/workspace-changes"
	"go-harness/tui/client"
)

type changeKey struct {
	id  string
	seq int64
}

type changeCard struct {
	summary   workspacechanges.Summary
	ready     bool
	available bool
	expanded  bool
}

type changeReview struct {
	changeKey
	card            *changeCard
	file            *workspacechanges.ChangedFile
	status          string
	rev             uint64
	diff            *editor.DiffState
	line            int
	scroll          ui.ListState
	index           int
	focusNavigation bool
	positions       map[int]reviewPosition
	restore         float64
}

func (a *desktop) openChanges(id string, seq int64) {
	a.openChangeReview(changeKey{id, seq}, -1)
}

func (a *desktop) changeCardFor(key changeKey) *changeCard {
	if cached := a.changeCards[key]; cached != nil {
		return cached
	}
	if a.changeCards == nil {
		a.changeCards = make(map[changeKey]*changeCard)
	}
	card := &changeCard{}
	a.changeCards[key] = card
	service := a.changes
	go func() {
		summary, ok := service.Summary(key.id, key.seq)
		a.win.Update(func() {
			// A saved review can still reference this card after a session switch.
			if a.closed {
				return
			}
			card.summary, card.ready, card.available = summary, true, ok
		})
	}()
	return card
}

func (a *desktop) openChangeReview(key changeKey, index int) {
	if a.changes == nil || key.id != a.focusID {
		return
	}
	a.showInspector(inspectorChanges)
	review := a.review
	if review == nil || review.changeKey != key {
		review = &changeReview{changeKey: key, card: a.changeCardFor(key)}
		a.review = review
	}
	if index < 0 {
		review.returnToList()
	} else {
		a.openDiff(review, index)
	}
}

type reviewPosition struct {
	y          float64
	horizontal bool
}

// Keep only coordinates, never a second copy of a potentially large patch.
func (r *changeReview) remember() {
	if r.diff == nil {
		return
	}
	if r.positions == nil {
		r.positions = make(map[int]reviewPosition)
	}
	y := r.diff.ScrollY()
	if r.restore > 0 {
		y = r.restore
	}
	r.positions[r.index] = reviewPosition{y, !r.diff.Wrap}
}

func (r *changeReview) returnToList() {
	r.remember()
	r.rev++
	r.file, r.diff, r.status = nil, nil, ""
}

func (a *desktop) openDiff(review *changeReview, index int) {
	if index < 0 || index >= len(review.card.summary.Files) {
		return
	}
	review.remember()
	review.focusNavigation = true
	review.index = index
	review.restore = 0
	review.line = 1
	review.rev++
	rev := review.rev
	file := &review.card.summary.Files[index]
	review.file, review.diff, review.status = file, nil, tr("正在生成差异…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		diff, err := a.changes.Diff(ctx, review.id, review.seq, index)
		var viewer *editor.DiffState
		var status string
		switch {
		case err != nil:
			status = err.Error()
		case diff == nil:
			status = tr("文件差异已不可用")
		case file.Status == "renamed" && file.SameContent:
			status = tr("仅路径变化，内容一致")
		case diff.Kind != "text":
			status = tr("后端未提供此文件的文本差异")
		case len(diff.Hunks) == 0:
			status = tr("没有文本行变更")
		default:
			viewer = newDiffViewer(diff)
			if diff.Coarse {
				status = tr("此差异按整段替换显示")
			}
		}
		a.win.Update(func() {
			if a.closed || review.rev != rev {
				return
			}
			review.status, review.diff = status, viewer
			if viewer != nil {
				pos := review.positions[index]
				viewer.Wrap = !pos.horizontal
				viewer.KeepScrollbars = pos.horizontal
				review.restore = pos.y
				review.line = firstChangeLine(diff)
			}
		})
	}()
}

func newDiffViewer(diff *workspacechanges.FileDiff) *editor.DiffState {
	patch := editor.FilePatch{Hunks: make([]editor.PatchHunk, len(diff.Hunks))}
	if diff.Before {
		patch.OldName = diff.Path
	}
	if diff.After {
		patch.NewName = diff.Path
	}
	for i, h := range diff.Hunks {
		patch.Hunks[i] = editor.PatchHunk{
			OldStart: h.OldStart, OldLines: h.OldLines,
			NewStart: h.NewStart, NewLines: h.NewLines, Lines: h.Lines,
		}
	}
	viewer := &editor.DiffState{Layout: editor.DiffUnified, Indicators: editor.DiffClassic}
	viewer.SetPatch(patch)
	return viewer
}

var changesIcon = workbenchSVG(`<rect x="5" y="4" width="14" height="16" rx="2"/><path d="M9 10h6m-3-3v6m-3 3h6"/>`)

func (a *desktop) renderChangeCard(c *ui.Context, it *client.Item) {
	if it.ChangeFailed {
		a.captureNotice(c, it.Turn)
		return
	}
	const previewLimit = 3
	key := changeKey{a.focusID, it.ChangeSeq}
	card := a.changeCardFor(key)
	summary := card.summary
	title := tr("工作区变化")
	if card.available {
		title = changedFilesLabel(summary.Total)
	} else if it.ChangeCount != nil {
		title = changedFilesLabel(*it.ChangeCount)
	}
	t := c.Theme()
	ui.Column(c).FillWidth().MinWidth(0).Radius(10).Border(1, t.Border).Children(func() {
		ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Padding(9, 11).Gap(9).
			Background(t.Surface).Radius(9, 9, 0, 0).Children(func() {
			ui.Row(c).Size(30, 30).Shrink(0).Radius(7).AlignItems(ui.Center).Justify(ui.Center).
				Background(t.Accent.Alpha(0.10)).Children(func() {
				ui.Icon(c, changesIcon).Size(17, 17).TextColor(t.Accent)
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, title).FontSize(13).FontWeight(650).SingleLine().Ellipsis("…")
				if it.Turn > 0 {
					small(c, fmt.Sprintf(tr("第 %d 轮"), it.Turn))
				}
			})
			if ui.Button(c, tr("查看变更")).Height(28).Padding(0, 9).FontSize(12).Shrink(0).Clicked() {
				a.openChanges(key.id, key.seq)
			}
		})
		ui.Column(c).FillWidth().MinWidth(0).Padding(3, 5).Children(func() {
			if !card.available {
				status := tr("正在读取变更…")
				if card.ready {
					status = tr("此回合的变更快照已不可用")
				}
				ui.Text(c, status).Padding(5, 6).FontSize(12).TextColor(t.TextMuted)
				return
			}
			changeScope(c, summary)
			visible := len(summary.Files)
			if !card.expanded {
				visible = min(visible, previewLimit)
			}
			for i, file := range summary.Files[:visible] {
				if changeFileButton(c.Key(file.Display), file).Clicked() {
					a.openChangeReview(key, i)
				}
			}
			if len(summary.Files) > previewLimit {
				label := fmt.Sprintf(tr("再显示 %d 个文件"), len(summary.Files)-previewLimit)
				if card.expanded {
					label = tr("收起文件列表")
				}
				button := sidebarButton(c.Key("all changed files"), label).Height(28).AlignSelf(ui.Start)
				if button.Expanded(card.expanded).Clicked() {
					a.thread.HoldPlace()
					card.expanded = !card.expanded
					c.AnimationFrame()
				}
				button.Children(func() {
					ui.Text(c, label).FontSize(12).TextColor(t.TextMuted)
					drawProcessChevron(c, card.expanded)
				})
			}
			if summary.Total > len(summary.Files) {
				ui.Text(c, changeCoverageLabel(summary)).Padding(5, 6).FontSize(12).TextColor(t.TextMuted)
			}
		})
	})
}

func changedFilesLabel(count int) string {
	return fmt.Sprintf(tr("工作区变化 · %d 个文件"), count)
}

func changeCoverageLabel(summary workspacechanges.Summary) string {
	return fmt.Sprintf(tr("快照包含 %d 个文件的详情"), len(summary.Files))
}

func changeSource(file workspacechanges.ChangedFile) string {
	if file.ToolVerified {
		return tr("已核验工具写入")
	}
	return tr("来源未确认")
}

func changeScope(c *ui.Context, summary workspacechanges.Summary) {
	if summary.Total > len(summary.Files) || slices.ContainsFunc(summary.Files, func(f workspacechanges.ChangedFile) bool { return !f.ToolVerified }) {
		small(c, tr("回合期间的工作区变化，可能包含手动编辑。"))
	}
}

func changeLabel(status string) string {
	switch status {
	case "added":
		return tr("新增")
	case "deleted":
		return tr("删除")
	case "modified":
		return tr("修改")
	case "renamed":
		return tr("改名")
	}
	return ""
}

func changeBadge(c *ui.Context, f workspacechanges.ChangedFile) {
	label := changeLabel(f.Status)
	if label == "" {
		return
	}
	t := c.Theme()
	col := t.Accent
	switch f.Status {
	case "added":
		col = t.Success
	case "deleted":
		col = t.Danger
	}
	ui.Text(c, label).Shrink(0).FontSize(12).TextColor(col).Background(col.Alpha(.11)).Radius(5).Padding(2, 5)
}

func fileCounts(c *ui.Context, f workspacechanges.ChangedFile) {
	if !f.SameContent && !f.Binary && !f.Oversized {
		changeCounts(c, f.Added, f.Deleted)
	}
}

func changeFileButton(c *ui.Context, file workspacechanges.ChangedFile) ui.Element {
	t := c.Theme()
	description := file.Display
	if file.OldDisplay != "" {
		description += tr("\n原路径 ") + file.OldDisplay
	}
	button := sidebarButton(c, file.Display).FillWidth().MinWidth(0).Height(30).Padding(0, 6).Gap(5).Tooltip(description).Description(changeLabel(file.Status) + " " + description + " · " + changeSource(file))
	if file.OldDisplay != "" {
		button.Height(49)
	}
	button.Children(func() {
		changeBadge(c, file)
		ui.Column(c).Grow(1).MinWidth(0).Children(func() {
			ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Children(func() {
				separator := strings.LastIndexAny(file.Display, `/\`) + 1
				if separator > 0 {
					ui.Text(c, file.Display[:separator]).MinWidth(0).MaxWidthPercent(46).SingleLine().Ellipsis("…").TextColor(t.TextMuted)
				}
				ui.Text(c, file.Display[separator:]).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			})
			if file.OldDisplay != "" {
				ui.Text(c, tr("原 · ")+file.OldDisplay).FontSize(11).TextColor(t.TextMuted).SingleLine().Ellipsis("…")
			}
		})
		ui.Text(c, changeSource(file)).FontSize(11).TextColor(t.TextMuted).Shrink(0)
		fileCounts(c, file)
	})
	return button
}

func (a *desktop) captureNotice(c *ui.Context, turn int) {
	ui.Column(c).FillWidth().MinWidth(0).Gap(3).Padding(8, 10).Radius(8).Background(c.Theme().Surface).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, fmt.Sprintf(tr("第 %d 轮 · 变更采集失败"), turn)).FontSize(12).FontWeight(650).Grow(1).MinWidth(0)
			if a.canUseInspectorTab(inspectorFiles) && ghost(c, tr("查看当前文件")).FontSize(12).Height(25).Clicked() {
				a.showFile(a.focusID, ".", true)
			}
		})
		small(c, tr("文件可能已修改，但未能生成变更记录。"))
	})
}

func latestChange(conv *client.Conversation, key changeKey) (seq int64, failure int) {
	if conv == nil || conv.ID != key.id {
		return 0, 0
	}
	if conv.ChangeSeq > key.seq {
		seq = conv.ChangeSeq
	}
	return seq, conv.ChangeFailureTurn
}

func (a *desktop) changePanel(c *ui.Context, review *changeReview) {
	t := c.Theme()
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Padding(10).Gap(8).Children(func() {
		conv := a.conversation()
		seq, failure := latestChange(conv, review.changeKey)
		if failure > 0 {
			small(c, fmt.Sprintf(tr("第 %d 轮采集失败 · 当前显示历史记录"), failure))
		}
		if seq > 0 {
			label := tr("查看最新变更")
			if failure > 0 {
				label = fmt.Sprintf(tr("查看第 %d 轮变更"), conv.ChangeTurn)
			}
			if ghost(c, label).Height(25).FontSize(12).AlignSelf(ui.End).Clicked() {
				a.openChanges(review.id, seq)
				return
			}
		}
		if review.file != nil {
			a.diffDetail(c, review)
			return
		}
		if !review.card.available {
			ui.Text(c, tr("回合变更")).FontWeight(650)
			if !review.card.ready {
				small(c, tr("正在读取变更…"))
				return
			}
			small(c, tr("此回合的变更快照已不可用"))
			return
		}
		summary := review.card.summary
		ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Padding(8, 9).Gap(8).Radius(8).Background(t.Surface).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, changedFilesLabel(summary.Total)).FontWeight(650).SingleLine().Ellipsis("…")
				small(c, fmt.Sprintf(tr("第 %d 轮"), summary.Turn))
			})
			changeCounts(c, summary.Added, summary.Deleted)
		})
		changeScope(c, summary)
		ui.List(c.Key("changed files"), &review.scroll, len(summary.Files), func(i int) {
			file := summary.Files[i]
			if changeFileButton(c.Key(file.Display), file).Clicked() {
				a.openDiff(review, i)
			}
		}).Grow(1).MinHeight(0).Gap(1).PaddingX(3)
		if summary.Total > len(summary.Files) {
			small(c, changeCoverageLabel(summary))
		}
	})
}

func changeCounts(c *ui.Context, added, deleted int) {
	ui.Text(c, fmt.Sprintf("+%d", added)).Shrink(0).FontSize(11).TextColor(c.Theme().Success)
	ui.Text(c, fmt.Sprintf("−%d", deleted)).Shrink(0).FontSize(11).TextColor(c.Theme().Danger)
}

func (a *desktop) diffDetail(c *ui.Context, r *changeReview) {
	f := *r.file
	n := len(r.card.summary.Files)
	row := func(fn func()) { ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Children(fn) }
	button := func(label string) ui.Element { return ghost(c, label).FontSize(12).Height(26).PaddingX(5) }
	back, step := false, 0
	if n > 1 {
		c.OnShortcut(ui.Ctrl, ui.KeyJ, func() { a.openDiff(r, r.index+1) })
		c.OnShortcut(ui.Ctrl, ui.KeyK, func() { a.openDiff(r, r.index-1) })
	}
	row(func() {
		list := button(tr("‹ 列表")).Label(tr("返回变更列表"))
		// Keep scoped shortcuts alive when the next file has no editor (e.g. a pure rename).
		if r.focusNavigation {
			list.Focus()
			r.focusNavigation = false
		}
		back = list.Clicked()
		small(c, fmt.Sprintf(tr("第 %d 轮 · 历史快照"), r.card.summary.Turn))
		ui.Spacer(c)
		if n > 1 {
			if button("←").Label(tr("上一文件")).Tooltip(tr("上一文件  Ctrl+K")).Disabled(r.index == 0).Clicked() {
				step = -1
			}
			ui.Text(c, fmt.Sprintf("%d / %d", r.index+1, n)).FontSize(12).FontWeight(650).SingleLine().Shrink(0)
			if button("→").Label(tr("下一文件")).Tooltip(tr("下一文件  Ctrl+J")).Disabled(r.index == n-1).Clicked() {
				step = 1
			}
		}
	})
	if back {
		r.returnToList()
		return
	}
	if step != 0 {
		a.openDiff(r, r.index+step)
		return
	}
	row(func() {
		changeBadge(c, f)
		ui.Text(c, f.Display).Grow(1).MinWidth(0).MaxLines(2).Ellipsis("…").Tooltip(f.Display).FontWeight(650)
		fileCounts(c, f)
	})
	if f.OldDisplay != "" {
		ui.Text(c, tr("原路径   ")+f.OldDisplay).FontSize(12).TextColor(c.Theme().TextMuted).MaxLines(2).Ellipsis("…").Tooltip(f.OldDisplay)
	}
	row(func() {
		small(c, changeSource(f))
		ui.Spacer(c)
		if v := r.diff; v != nil {
			label := tr("改用横滚")
			if !v.Wrap {
				label = tr("改用折行")
			}
			if button(label).Clicked() {
				v.Wrap = !v.Wrap
				v.KeepScrollbars = !v.Wrap
			}
		}
		if f.Status != "deleted" && button(tr("打开当前文件")).Clicked() {
			a.inspectPath(f.Path, r.line)
		}
	})
	if r.status != "" {
		small(c, r.status)
	}
	if v := r.diff; v != nil {
		if r.restore > 0 && v.ViewportHeight() > 0 {
			v.SetScrollY(r.restore)
			r.restore = 0
		}
		editor.DiffView(c.Key(r.rev), v).Label(tr("文件差异")).Grow(1).MinHeight(0).FillWidth()
		if r.restore > 0 {
			c.AnimationFrame()
		}
	}
}
