package main

import (
	"cmp"
	_ "embed"
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

const projectPageSize = 5

//go:embed assets/goharness-agent-sidebar.svg
var goHarnessIconSVG []byte

var goHarnessIcon = ui.MustParseSVG(goHarnessIconSVG)

type projectGroup struct {
	project  workspace
	sessions []*client.SessionSummary
}

type sidebarRow struct {
	key      string
	group    *projectGroup
	session  *client.SessionSummary
	title    string
	more     int
	expanded bool
}

func (a *desktop) projectGroups() []*projectGroup {
	var groups []*projectGroup
	byPath := make(map[string]*projectGroup)
	bySession := make(map[string]*projectGroup)
	add := func(w workspace) *projectGroup {
		key := pathKey(w.Path)
		if group := byPath[key]; group != nil {
			return group
		}
		group := &projectGroup{project: w}
		groups = append(groups, group)
		byPath[key] = group
		return group
	}
	// The registry appends new projects, so reverse its order for same-second ties.
	for _, w := range slices.Backward(a.projects.Items) {
		group := add(w)
		for _, id := range w.SessionIDs {
			bySession[id] = group
		}
	}
	if a.focusPath != "" {
		add(workspace{Path: a.focusPath, Title: labelPath(a.focusPath)})
	}
	appendSession := func(s *client.SessionSummary) {
		group := bySession[s.SessionID]
		if group == nil {
			group = add(workspace{Path: s.Cwd, Title: labelPath(s.Cwd)})
		}
		group.sessions = append(group.sessions, s)
	}
	// Child details use a scoped follow and must not create a top-level session row.
	if conv := a.conversation(); a.child == nil && conv != nil && !slices.ContainsFunc(a.recent, func(s client.SessionSummary) bool { return s.SessionID == conv.ID }) {
		appendSession(&client.SessionSummary{SessionID: conv.ID, Cwd: a.focusPath})
	}
	for i := range a.recent {
		appendSession(&a.recent[i])
	}
	slices.SortStableFunc(groups, func(x, y *projectGroup) int {
		xPinned, yPinned := a.projectPrefs[pathKey(x.project.Path)].Pinned, a.projectPrefs[pathKey(y.project.Path)].Pinned
		if xPinned == yPinned {
			return cmp.Compare(y.project.CreatedAt, x.project.CreatedAt)
		}
		if xPinned {
			return -1
		}
		return 1
	})
	return groups
}

func (a *desktop) sidebarRows() []sidebarRow {
	var rows []sidebarRow
	query := strings.ToLower(strings.TrimSpace(a.search))
	if a.pendingOnly {
		query = ""
	}
	filtering := query != "" || a.pendingOnly || a.archived
	for _, group := range a.projectGroups() {
		w := group.project
		key := pathKey(w.Path)
		pref := a.projectPrefs[key]
		if pref.Hidden && !a.pendingOnly && !a.archived {
			continue
		}
		expanded := filtering || !pref.Collapsed
		start := len(rows)
		rows = append(rows, sidebarRow{key: "project:" + key, group: group, expanded: expanded})
		if !expanded {
			continue
		}
		limit := max(projectPageSize, a.projectLimits[key])
		count := 0
		projectMatches := query == "" || strings.Contains(strings.ToLower(w.Title+" "+w.Path), query)
		for _, s := range group.sessions {
			if a.pendingOnly {
				if !a.hasPending(s.SessionID) {
					continue
				}
			} else if slices.Contains(a.projects.Archived, s.SessionID) != a.archived {
				continue
			}
			title := s.SessionTitle()
			if conv := a.conversation(); conv != nil && conv.ID == s.SessionID && conv.Title != "" {
				title = conv.Title
			}
			if title == "" {
				title = tr("新聊天")
			}
			if !projectMatches && !strings.Contains(strings.ToLower(title), query) {
				continue
			}
			count++
			if !filtering && count > limit {
				continue
			}
			rows = append(rows, sidebarRow{key: s.SessionID, group: group, title: title, session: s})
		}
		if count == 0 && (a.pendingOnly || a.archived || !projectMatches) {
			rows = rows[:start]
		} else if !filtering && count > limit {
			rows = append(rows, sidebarRow{key: "more:" + key, group: group, more: count - limit})
		}
	}
	return rows
}

func (a *desktop) hasPending(id string) bool {
	return a.pending(id, func(*client.Ask) bool { return true }) != nil
}

func (a *desktop) navigation(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Width(a.sidebarWidth).Shrink(0).FillHeight().Padding(11, 10, 8, 8).Gap(7).
		Background(workbenchColors(c).frame).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(2).Padding(1, 0, 3, 4).Children(func() {
			ui.Row(c).Grow(1).AlignItems(ui.Center).Gap(7).Children(func() {
				ui.Image(c, goHarnessIcon).Size(26, 26).Shrink(0)
				ui.Text(c, "GoHarness").FontSize(17).FontWeight(680)
			})
			if desktopIconButton(c, scheduleIcon, tr("全局调度"), 29, 30).Disabled(!a.hasCapability("schedule/catalog")).Clicked() {
				a.openSchedules("")
			}
			if desktopIconButton(c, searchIcon, tr("搜索会话"), 29, 30).Tooltip(tr("搜索会话  Ctrl+F")).Clicked() {
				if a.searchOpen && !a.pendingOnly {
					a.closeSearch()
				} else {
					a.openSearch()
				}
			}
		})
		path := a.newChatPath()
		newChat := sidebarButton(c, tr("新建会话")).FillWidth().Height(34).
			Tooltip(a.newChatLabel(path) + "  Ctrl+N").Disabled(a.store == nil || a.creating)
		newChat.Children(func() {
			sidebarIcon(c, composeIcon)
			ui.Text(c, tr("新建会话")).FontWeight(600)
		})
		if newChat.Clicked() {
			a.create(path)
		}
		if a.searchOpen {
			if a.pendingOnly {
				if ghost(c, tr("搜索已暂停 · 返回全部")).FillWidth().Height(32).Clicked() {
					a.openSearch()
				}
			} else {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					field := ui.TextInput(c, &a.search).Label(tr("搜索项目或会话标题")).Placeholder(tr("搜索项目或会话标题")).Search().Grow(1).MinWidth(0)
					if a.searchFocus {
						field.Focus()
						a.searchFocus = false
					}
					a.shortcutEditor(field)
					field.OnTextKey(func(k ui.TextKey) bool {
						if k.Key != ui.KeyEscape || k.Mods != 0 {
							return false
						}
						a.closeSearch()
						a.win.Invalidate()
						return true
					})
					if a.search != "" && desktopIconButton(c, closeIcon, tr("清除搜索"), 26, 30).Clicked() {
						a.search = ""
						a.searchFocus = true
					}
				})
			}
		}
		ui.Row(c).PaddingX(5).AlignItems(ui.Center).Children(func() {
			small(c, tr("项目"))
			ui.Spacer(c)
			if ghost(c, "＋").PaddingX(6).Height(27).Label(tr("打开项目文件夹")).Tooltip(tr("打开项目文件夹")).Disabled(a.store == nil || a.creating).Clicked() {
				a.pickFolder()
			}
		})
		list, rows := a.navigationRows()
		if a.pendingOnly && len(rows) == 0 {
			small(c, tr("暂无待处理会话"))
		} else if len(rows) == 0 && strings.TrimSpace(a.search) != "" {
			small(c, tr("未找到匹配的项目或会话"))
		} else if a.archived && len(rows) == 0 {
			small(c, tr("暂无归档会话"))
		}
		list.Key = func(i int) any { return rows[i].key }
		ui.List(c.Key(list), list, len(rows), func(i int) {
			row := rows[i]
			switch {
			case row.session != nil:
				a.sessionRow(c, row)
			case row.more != 0:
				key := pathKey(row.group.project.Path)
				if ghost(c, tr("展开显示")).Tooltip(fmt.Sprintf(tr("还有 %d 条聊天"), row.more)).
					TextColor(t.TextMuted).Justify(ui.Start).FillWidth().Padding(5, 35).Clicked() {
					a.sideList.HoldPlace()
					a.projectLimits[key] = max(projectPageSize, a.projectLimits[key]) + projectPageSize
				}
			default:
				a.projectRow(c, row)
			}
		}).Grow(1).MinHeight(0).Gap(2)
		a.sidebarFilters(c)
	})
}

func (a *desktop) closeSearch() {
	a.searchOpen, a.searchFocus, a.search = false, false, ""
	// Escape runs while the disappearing search input still owns text focus.
	if a.conversation() != nil && a.child == nil {
		a.pendingComposer = &composerRequest{id: a.focusID, fromSearch: true}
	}
}

// Preserve the ordinary list's keyed anchor and partial-row offset while
// filtering. Consume a deliberate selection only once on leaving search.
func (a *desktop) navigationRows() (*ui.ListState, []sidebarRow) {
	query := strings.TrimSpace(a.search)
	list := &a.sideList
	switch {
	case a.pendingOnly:
		list = &a.pendingList
	case query != "":
		list = &a.filteredList
		if a.filterArchived != a.archived || query != a.filterQuery {
			list.ScrollTo(0, ui.Start)
		}
	case a.archived:
		list = &a.archivedList
	}
	a.filterArchived, a.filterQuery = a.archived, query
	reveal := ""
	if query == "" {
		if !a.pendingOnly && a.searchResult == a.focusID {
			reveal = a.searchResult
		}
		a.searchResult = ""
	}
	if reveal != "" && !a.archived {
		a.expandThroughSession(reveal)
	}
	rows := a.sidebarRows()
	if reveal != "" {
		for i, row := range rows {
			if row.session != nil && row.key == reveal {
				list.ScrollIntoView(i)
				break
			}
		}
	}
	return list, rows
}

func (a *desktop) expandThroughSession(id string) {
	for _, group := range a.projectGroups() {
		path := group.project.Path
		key := pathKey(path)
		pref := a.projectPrefs[key]
		if pref.Hidden {
			continue
		}
		count := 0
		for _, s := range group.sessions {
			if slices.Contains(a.projects.Archived, s.SessionID) {
				continue
			}
			count++
			if s.SessionID != id {
				continue
			}
			pref.Collapsed = false
			a.saveProjectPreference(path, pref)
			if count > max(projectPageSize, a.projectLimits[key]) {
				a.projectLimits[key] = (count + projectPageSize - 1) / projectPageSize * projectPageSize
			}
			return
		}
	}
}

func (a *desktop) openSearch() {
	a.closeBodyFind(false)
	a.sidebar, a.searchOpen, a.searchFocus = true, true, true
	a.pendingOnly = false
}

// Keep the modal opener on the current editor for pointer activation.
// Keyboard navigation still gives the button focus.
func settingsButton(c *ui.Context) ui.Element {
	return desktopIconButton(c, settingsIcon, tr("系统设置"), 27, 30).Tooltip(tr("系统设置  Ctrl+,")).KeepFocus()
}

func (a *desktop) sidebarFilters(c *ui.Context) {
	ui.Row(c).FillWidth().Padding(5, 0, 0, 0).AlignItems(ui.Center).Gap(5).
		BorderWidth(1, 0, 0, 0).BorderColor(c.Theme().Border).Children(func() {
		pending := tr("待处理")
		if a.store != nil && len(a.store.Asks) != 0 {
			pending = fmt.Sprintf(tr("待处理 %d"), len(a.store.Asks))
		}
		for i, label := range []string{tr("全部"), pending, tr("归档")} {
			selected := (i == 0 && !a.pendingOnly && !a.archived) || (i == 1 && a.pendingOnly) || (i == 2 && a.archived)
			button := ghost(c.Key(i), label).Height(30).PaddingX(5).FontSize(12)
			if selected {
				button.Background(workbenchColors(c).selected).TextColor(workbenchColors(c).accent)
			}
			if button.Clicked() {
				a.pendingOnly, a.archived = i == 1, i == 2
			}
		}
		ui.Spacer(c)
		if settingsButton(c).Disabled(a.store == nil).Clicked() {
			a.openSystemSettings()
		}
	})
}

func (a *desktop) sessionBadge(row *client.SessionSummary, t *ui.Theme) (label string, icon *ui.SVG, color ui.Color) {
	questionColor, draftColor := ui.Hex("#7043bb"), ui.Hex("#536982")
	approvalColor := ui.Hex("#b45309")
	if t.Dark {
		questionColor, draftColor = ui.Hex("#c4a1ff"), ui.Hex("#a6b7cb")
		approvalColor = t.Warning
	}
	if ask := a.pending(row.SessionID, func(*client.Ask) bool { return true }); ask != nil {
		if ask.Kind == client.AskQuestion {
			return tr("待回答"), sessionQuestionIcon, questionColor
		}
		return tr("待审批"), sessionApprovalIcon, approvalColor
	}
	state := a.activity[row.SessionID]
	running := row.Running
	if state.known {
		running = state.running
	}
	conv := a.conversation()
	if running || (conv != nil && conv.ID == row.SessionID && conv.Running) {
		return tr("运行中"), sessionRunningIcon, t.Accent
	}
	if state.failure != "" || (conv != nil && conv.ID == row.SessionID && conv.TurnOutcome == "error") {
		return tr("失败"), sessionFailureIcon, t.Danger
	}
	if a.views[row.SessionID].Draft != "" || len(a.attachments[row.SessionID]) > 0 {
		return tr("草稿"), sessionDraftIcon, draftColor
	}
	return "", nil, ui.Transparent
}

func (a *desktop) sessionRow(c *ui.Context, row sidebarRow) {
	label, icon, color := a.sessionBadge(row.session, c.Theme())
	tooltip := row.title
	if label != "" {
		tooltip += " · " + label
	}
	bar := ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 10, 0, 12).Radius(7)
	background := workbenchColors(c).frame
	active := row.key == a.focusID
	if active {
		background = workbenchColors(c).selected
		bar.Background(background)
	}
	menu := func(m *ui.Menu) {
		a.sessionMenu(m, row.key, row.title, row.session.Running)
	}
	if a.store != nil {
		bar.ContextMenu(menu)
	}
	bar.Children(func() {
		button := sidebarButton(c, row.title).Grow(1).MinWidth(0).Height(31).Padding(2, 3, 2, 5).
			Gap(4).Tooltip(tooltip).Disabled(a.creating)
		button.Children(func() {
			if icon != nil {
				ui.Icon(c, icon).Size(14, 14).Shrink(0).TextColor(color)
			} else {
				ui.Box(c).Size(14, 14).Shrink(0)
			}
			title := ui.Text(c, row.title).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").FontSize(13)
			if active {
				title.FontWeight(650)
			}
		})
		if button.Clicked() {
			a.navigateSession(row.key, row.session.Cwd)
			a.searchResult = ""
			if !a.pendingOnly && strings.TrimSpace(a.search) != "" && a.focusID == row.key {
				a.searchResult = row.key
			}
			if ask := a.pending(row.key, func(*client.Ask) bool { return true }); ask != nil {
				a.askID = ask.EventID
			}
		}
		if button.Hovered() {
			background = c.Theme().SurfaceHover
		}
		shown := bar.Hovered() || bar.FocusWithin()
		sidebarRowActions(c, 10, 0, background, shown, func() {
			more := desktopIconButton(c, moreIcon, tr("会话操作 ")+row.title, 25, 28)
			more.PopoverMenuButton(menu)
			if !shown {
				more.PassThrough()
			}
		})
	})
}

func (a *desktop) projectRow(c *ui.Context, row sidebarRow) {
	w, t := row.group.project, c.Theme()
	key := pathKey(w.Path)
	pref := a.projectPrefs[key]
	title := a.projectLabel(w.Path)
	verb, icon := tr("展开"), folderIcon
	if row.expanded {
		verb, icon = tr("收起"), folderOpenIcon
	}
	summary := fmt.Sprintf(tr("%s，%d 条聊天，%s"), title, len(row.group.sessions), w.Path)
	// MyGo overlays the scroll thumb on the list's right edge.
	bar := ui.Row(c).FillWidth().AlignItems(ui.Center).Radius(8).Padding(0, 12, 0, 0)
	background := workbenchColors(c).frame
	if key == pathKey(a.newChatPath()) {
		background = t.Background
		bar.Background(background)
	}
	if a.store != nil && w.Path != "" && !a.pendingOnly && !a.archived {
		bar.ContextMenu(func(m *ui.Menu) { a.projectMenu(m, row.group) })
	}
	bar.Children(func() {
		toggle := sidebarButton(c, verb+tr("项目 ")+title).Grow(1).MinWidth(0).Height(32).Description(summary)
		toggle.Children(func() {
			sidebarIcon(c, icon)
			if hint := a.projectHint(w.Path); hint != "" {
				ui.Text(c, a.projectTitle(w.Path)).MaxWidthPercent(50).MinWidth(0).MaxLines(1).Ellipsis("…").FontWeight(600)
				ui.Text(c, "· "+hint).FontSize(12).TextColor(t.TextMuted).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…")
			} else {
				ui.Text(c, title).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").FontWeight(600)
			}
			if pref.Pinned {
				sidebarIcon(c, pinIcon)
			}
		})
		ui.TooltipBase(c, toggle, func(tip ui.Element) {
			tip.AttachTo(toggle, ui.AnchorEnd, ui.AnchorStart).MarginStart(5).
				MinWidth(205).MaxWidth(365).Padding(10, 13).Radius(9).Background(t.Background).Border(1, t.Border).
				Children(func() {
					ui.Column(c).Gap(4).Children(func() {
						ui.Text(c, title).FontWeight(650)
						small(c, fmt.Sprintf(tr("%d 条聊天"), len(row.group.sessions)))
						if w.Path != "" {
							small(c, w.Path)
						}
					})
				})
		})
		if toggle.Clicked() {
			a.selectProject(w.Path)
			if !a.pendingOnly && !a.archived && strings.TrimSpace(a.search) == "" {
				pref.Collapsed = row.expanded
				if pref.Collapsed {
					delete(a.projectLimits, key)
				}
				a.sideList.HoldPlace()
				a.saveProjectPreference(w.Path, pref)
			}
		}
		if w.Path != "" && a.store != nil && !a.pendingOnly && !a.archived {
			if toggle.Hovered() {
				background = t.SurfaceHover
			}
			shown := bar.Hovered() || bar.FocusWithin()
			sidebarRowActions(c, 12, 2, background, shown, func() {
				more := sidebarButton(c, tr("项目操作 ")+title).Width(27).Height(30).Padding(0).
					Justify(ui.Center).Tooltip(tr("项目操作"))
				more.Children(func() { sidebarIcon(c, moreIcon) })
				more.PopoverMenuButton(func(m *ui.Menu) { a.projectMenu(m, row.group) })
				create := sidebarButton(c, fmt.Sprintf(tr("在 %s 新建聊天"), title)).Width(27).Height(30).Padding(0).
					Justify(ui.Center).Disabled(a.creating).Tooltip(a.newChatLabel(w.Path))
				create.Children(func() { sidebarIcon(c, composeIcon) })
				if !shown {
					more.PassThrough()
					create.PassThrough()
				}
				if create.Clicked() {
					a.create(w.Path)
				}
			})
		}
	})
}

// Floating actions leave the title's layout intact, including on hover.
func sidebarRowActions(c *ui.Context, right, gap float32, background ui.Color, shown bool, children func()) {
	actions := ui.Row(c).Absolute().Right(right).Top(1).Bottom(1).AlignItems(ui.Center).PassThrough()
	if !shown {
		actions.Opacity(0)
	}
	actions.Children(func() {
		ui.Box(c).Width(8).FillHeight().Shrink(0).Gradient(background.Alpha(0), background, 90).PassThrough()
		ui.Row(c).FillHeight().AlignItems(ui.Center).Gap(gap).Background(background).PassThrough().Children(children)
	})
}

func sidebarButton(c *ui.Context, label string) ui.Element {
	button := ui.ButtonBase(c).Label(label).Radius(8).Padding(4, 8).Gap(8).AlignItems(ui.Center).Justify(ui.Start)
	if button.Hovered() {
		button.Background(c.Theme().SurfaceHover)
	}
	return button
}

func sidebarIcon(c *ui.Context, icon *ui.SVG) {
	ui.Icon(c, icon).Size(15, 15).Shrink(0).TextColor(c.Theme().TextMuted)
}

func lineIcon(path string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"><path d="` + path + `"/></svg>`))
}

var (
	composeIcon         = lineIcon("M12 5H5a1 1 0 0 0-1 1v13a1 1 0 0 0 1 1h13a1 1 0 0 0 1-1v-7M10 15l1-4 7-7 3 3-7 7-4 1Z")
	folderIcon          = lineIcon("M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2ZM3 10h18")
	folderOpenIcon      = lineIcon("M4 19V7a2 2 0 0 1 2-2h4l2 2h6a2 2 0 0 1 2 2v2M4 19l3-8h15l-3 8H4Z")
	pinIcon             = lineIcon("m14 4 6 6-3 1-2 4 1 2-2 2-9-9 2-2 2 1 4-2 1-3ZM5 19l4-4")
	moreIcon            = lineIcon("M5 12h.1M12 12h.1M19 12h.1")
	sessionRunningIcon  = lineIcon("M21 12a9 9 0 1 1-9-9m4 .9a9 9 0 0 1 4.1 4.1")
	sessionApprovalIcon = lineIcon("M12 2.5 21 6v5c0 5-3.8 8.7-9 11-5.2-2.3-9-6-9-11V6Zm0 5v5.5m0 3.2h.01")
	sessionQuestionIcon = lineIcon("M21 11.5a9 9 0 0 1-9 9c-1.5 0-2.9-.3-4.1-1L3 21l1.5-4.8A9 9 0 1 1 21 11.5ZM9.5 9a2.5 2.5 0 1 1 3.5 2.3c-.8.4-1 1-1 1.7m0 3h.01")
	sessionFailureIcon  = lineIcon("M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0ZM9 9l6 6m0-6-6 6")
	sessionDraftIcon    = lineIcon("m4 16-1 5 5-1L21 7l-4-4Zm11-11 4 4")
)
