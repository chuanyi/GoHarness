package main

import (
	"slices"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

const desktopDividerWidth = 5

type workbenchPalette struct {
	frame, canvas, selected, accent ui.Color
}

func workbenchColors(c *ui.Context) workbenchPalette {
	t := c.Theme()
	if t.Dark {
		return workbenchPalette{t.Surface, t.Background, t.Selection, t.Accent}
	}
	return workbenchPalette{ui.Hex("#f2f4f8"), ui.Hex("#ffffff"), ui.Hex("#eeebfb"), ui.Hex("#6056c2")}
}

var (
	sidebarIconSVG     = workbenchSVG(`<rect x="3" y="5" width="18" height="14" rx="3"/><path d="M10 5v14"/>`)
	backIcon           = lineIcon("m15 6-6 6 6 6")
	fileIcon           = lineIcon("M5 3h9l5 5v13H5zM14 3v6h5")
	childAvatarIcon    = lineIcon("M15.5 8a3.5 3.5 0 1 1-7 0 3.5 3.5 0 0 1 7 0ZM5 20v-2a4 4 0 0 1 4-4h6a4 4 0 0 1 4 4v2")
	sessionActionsIcon = workbenchSVG(`<g fill="currentColor" stroke="none"><circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/></g>`)
	workDetailsIcon    = workbenchSVG(`<circle cx="6" cy="8" r="2.2"/><circle cx="6" cy="16" r="2.2"/><path d="M11 8h9m-9 8h9"/>`)
	inspectorIcon      = workbenchSVG(`<rect x="3" y="5" width="18" height="14" rx="3"/><path d="M14 5v14"/>`)
	searchIcon         = workbenchSVG(`<circle cx="10.5" cy="10.5" r="6.5"/><path d="m16 16 5 5"/>`)
	scheduleIcon       = workbenchSVG(`<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>`)
	settingsIcon       = workbenchSVG(`<path d="m9 4 1-2h4l1 2 2 1 2-.1 2 3-1 2v3l1 2-2 3-2-.1-2 1-1 2h-4l-1-2-2-1-2 .1-2-3 1-2v-3l-1-2 2-3 2 .1z"/><circle cx="12" cy="11.5" r="3"/>`)
	minimizeIcon       = workbenchSVG(`<path d="M6 12h12"/>`)
	maximizeIcon       = workbenchSVG(`<rect x="6" y="6" width="12" height="12"/>`)
	restoreIcon        = workbenchSVG(`<path d="M9 6V4h11v11h-2"/><rect x="4" y="9" width="11" height="11"/>`)
	closeIcon          = workbenchSVG(`<path d="m6 6 12 12M6 18 18 6"/>`)
	sendIcon           = workbenchSVG(`<path d="M12 19V5m-6 6 6-6 6 6"/>`)
	stopIcon           = workbenchSVG(`<rect x="7" y="7" width="10" height="10" rx="1" fill="currentColor"/>`)
)

func workbenchSVG(path string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round">` + path + `</svg>`))
}

func desktopIconButton(c *ui.Context, icon *ui.SVG, label string, w, h float32) ui.Element {
	b := ui.ButtonBase(c).Label(label).Tooltip(label).Size(w, h).Shrink(0).Radius(6).
		AlignItems(ui.Center).Justify(ui.Center).TextColor(c.Theme().TextMuted)
	b.Children(func() { ui.Icon(c, icon).Size(16, 16) })
	if b.Hovered() {
		b.Background(c.Theme().SurfaceHover).TextColor(c.Theme().Text)
	}
	return b
}

func resizeDivider(c *ui.Context, width *float32, low, high float32, right bool) {
	t := c.Theme()
	handle := ui.Box(c).Width(desktopDividerWidth).Shrink(0).FillHeight().Cursor(ui.CursorResizeEW).
		Focusable().Label(tr("调整面板宽度"))
	if handle.Hovered() || handle.Focused() {
		handle.Background(t.Selection)
	}
	dx, _, _ := handle.Dragged()
	if handle.Shortcut(0, ui.KeyLeft) {
		dx = -12
	}
	if handle.Shortcut(0, ui.KeyRight) {
		dx = 12
	}
	if dx != 0 {
		if right {
			dx = -dx
		}
		*width = min(max(min(*width, high)+dx, low), high)
	}
}

func (a *desktop) titlebar(c *ui.Context) {
	ui.Row(c).Height(40).FillWidth().Shrink(0).AlignItems(ui.Center).Children(func() {
		label := tr("显示项目侧栏")
		if a.sidebar {
			label = tr("隐藏项目侧栏")
		}
		if desktopIconButton(c, sidebarIconSVG, label, 38, 32).Tooltip(label + "  Ctrl+B").Clicked() {
			a.toggleSidebar()
		}
		ui.Toolbar(c, func() {
			for _, name := range []string{"文件", "编辑", "视图", "工具", "帮助"} {
				button := ghost(c.Key(name), tr(name)).Label(tr(name) + tr("菜单")).Height(30).PaddingX(9).FontSize(13)
				if name == "工具" {
					button.KeepFocus()
				}
				button.PopoverMenuButton(func(m *ui.Menu) { a.windowMenu(m, name) })
			}
		}).Label(tr("GoHarness 主菜单")).Padding(0).Gap(0)
		ui.Box(c).Grow(1).FillHeight().DragWindow()
		if desktopIconButton(c, minimizeIcon, tr("最小化"), 46, 40).Clicked() {
			a.win.Minimize()
		}
		icon, label := maximizeIcon, tr("最大化")
		if a.win != nil && a.win.IsMaximized() {
			icon, label = restoreIcon, tr("还原窗口")
		}
		if desktopIconButton(c, icon, label, 46, 40).Clicked() {
			a.win.ToggleMaximize()
		}
		closeButton := desktopIconButton(c, closeIcon, tr("关闭窗口"), 46, 40).Radius(0).KeepFocus()
		if closeButton.Hovered() {
			closeButton.Background(ui.Hex("#e81123")).TextColor(ui.Hex("#ffffff"))
		}
		if closeButton.Clicked() {
			a.win.Close()
		}
	})
}

func (a *desktop) hasCapability(method string) bool {
	return a.store != nil && a.store.Transport().Has(method)
}

func (a *desktop) windowMenu(m *ui.Menu, name string) {
	a.menuOpen = true
	conv := a.conversation()
	switch name {
	case "文件":
		if m.Item(tr("新建会话")).Shortcut(ui.Ctrl, ui.KeyN).Disabled(a.store == nil || a.creating).Chosen() {
			a.newChat()
		}
		if m.Item(tr("打开项目文件夹…")).Disabled(a.store == nil || a.creating).Chosen() {
			a.pickFolder()
		}
		m.Separator()
		if conv != nil && conv.Header.ID != "" && a.child == nil {
			a.sessionMenu(m, conv.ID, conv.Title, conv.Running)
		} else {
			m.Item(tr("重命名")).Disabled(true)
			m.Item(tr("归档")).Disabled(true)
		}
		m.Separator()
		if m.Item(tr("关闭窗口")).Chosen() {
			a.win.Close()
		}
		if m.Item(tr("退出 GoHarness")).Chosen() {
			mygo.App.Quit()
		}
	case "编辑":
		m.EditItems()
		m.Separator()
		if m.Item(tr("搜索会话")).Shortcut(ui.Ctrl, ui.KeyF).Chosen() {
			a.openSearch()
		}
	case "视图":
		sidebarLabel, inspectorLabel, maximizeLabel := tr("显示项目侧栏"), tr("打开检查区"), tr("最大化")
		if a.sidebar {
			sidebarLabel = tr("隐藏项目侧栏")
		}
		if a.inspector {
			inspectorLabel = tr("收起检查区")
		}
		if a.win.IsMaximized() {
			maximizeLabel = tr("还原窗口")
		}
		if m.Item(sidebarLabel).Shortcut(ui.Ctrl, ui.KeyB).Chosen() {
			a.toggleSidebar()
		}
		terminalLabel := tr("显示终端")
		if a.inspector && a.activeInspectorTab() == inspectorShell {
			terminalLabel = tr("隐藏终端")
		}
		if m.Item(terminalLabel).Shortcut(ui.Ctrl, ui.KeyBackquote).Disabled(!a.canToggleTerminal()).Chosen() {
			a.toggleTerminal()
		}
		if m.Item(inspectorLabel).Disabled(a.child != nil || (!a.inspector && (conv == nil || conv.Header.ID == ""))).Chosen() {
			a.toggleInspector()
		}
		if m.Item(maximizeLabel).Chosen() {
			a.win.ToggleMaximize()
		}
	case "工具":
		if m.Item(tr("全局调度")).Disabled(!a.hasCapability("schedule/catalog")).Chosen() {
			a.openSchedules("")
		}
		if m.Item(tr("系统设置")).Shortcut(ui.Ctrl, ui.KeyComma).Disabled(a.store == nil).Chosen() {
			a.openSystemSettings()
			// A menu selection and the next build pass can share a frame.
			// Let MyGo restore the menu opener before the modal captures it.
			p := a.systemSettings
			p.waitForMenu = true
			a.win.Update(func() { p.waitForMenu = false })
		}
	case "帮助":
		if m.Item(tr("快捷键")).Chosen() {
			a.shortcuts = true
		}
		if m.Item(tr("关于 GoHarness")).Chosen() {
			a.about = true
		}
	}
}

func (a *desktop) renderHelp(c *ui.Context) {
	if a.shortcuts {
		ui.Modal(c, &a.shortcuts, func() {
			ui.Column(c).Gap(10).Children(func() {
				ui.Text(c, tr("快捷键")).Bold()
				ui.Text(c, tr("Ctrl+N   新建会话"))
				ui.Text(c, tr("Ctrl+B   显示或隐藏项目侧栏"))
				ui.Text(c, tr("Ctrl+,   系统设置"))
				ui.Text(c, tr("Ctrl+`   显示或隐藏终端（主会话）"))
				small(c, tr("终端聚焦时仅保留终端切换，其他组合键交给终端"))
				ui.Text(c, tr("Enter   发送，运行时插入当前回合"))
				ui.Text(c, tr("Ctrl+Enter   运行时排到下一回合"))
				ui.Text(c, tr("Shift+Enter   换行"))
				ui.Text(c, tr("Ctrl+F   搜索会话"))
				ui.Text(c, tr("Ctrl+Shift+F   查找正文"))
				if ui.Button(c, tr("关闭")).Clicked() {
					a.shortcuts = false
				}
			})
		})
	}
	if a.about {
		ui.Modal(c, &a.about, func() {
			ui.Column(c).Gap(10).Children(func() {
				ui.Text(c, "GoHarness").FontSize(22).Bold()
				ui.Text(c, tr("原生桌面工作台 · MyGo / Cordis / Typert"))
				if ui.Button(c, tr("关闭")).Clicked() {
					a.about = false
				}
			})
		})
	}
}

func (a *desktop) sessionBusy(id string, running bool) bool {
	if state := a.activity[id]; state.known {
		running = state.running
	}
	conv := a.conversation()
	return running || (conv != nil && conv.ID == id && conv.Running) || a.hasPending(id)
}

func (a *desktop) sessionMenu(m *ui.Menu, id, title string, running bool) {
	a.menuOpen = true
	if m.Item(tr("重命名")).Disabled(!a.hasCapability("session.rename")).Chosen() {
		a.renaming, a.titleEdit, a.renameOpen = id, title, true
	}
	label, method := tr("归档"), "workspace.archiveSession"
	if slices.Contains(a.projects.Archived, id) {
		label, method = tr("恢复归档"), "workspace.unarchiveSession"
	}
	if m.Item(label).Disabled(!a.hasCapability(method) || a.sessionBusy(id, running)).Chosen() {
		a.archiveSession(id, running)
	}
}

func (a *desktop) renderRename(c *ui.Context) {
	if !a.renameOpen {
		return
	}
	ui.Modal(c, &a.renameOpen, func() {
		ui.Column(c).Width(360).Gap(10).Children(func() {
			ui.Text(c, tr("重命名会话")).FontWeight(650)
			field := ui.TextInput(c, &a.titleEdit).Label(tr("会话标题")).FillWidth().AutoFocus()
			ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
				if ui.Button(c, tr("取消")).Clicked() {
					a.renameOpen = false
				}
				if ui.PrimaryButton(c, tr("保存标题")).Disabled(strings.TrimSpace(a.titleEdit) == "").Clicked() || field.Submitted() {
					a.renameSession()
				}
			})
		})
	})
}

func (a *desktop) composerKey(k ui.TextKey, conv *client.Conversation, draft *string) bool {
	if k.Key != ui.KeyEnter || (k.Mods != 0 && k.Mods != ui.Ctrl) || a.modalOpen() {
		return false
	}
	*draft = k.Text()
	a.sendComposer(conv, k.Mods == ui.Ctrl)
	if *draft != k.Text() {
		k.SetText(*draft)
	}
	return true
}

func (a *desktop) sendComposer(conv *client.Conversation, queue bool) {
	delivery := ""
	if conv.Running && !queue {
		delivery = "steer"
	}
	a.submit(delivery)
}

func (a *desktop) composerAction(c *ui.Context, conv *client.Conversation, hasDraft, sending, stopping bool, stop func()) bool {
	icon, label, hint := sendIcon, tr("发送"), tr("Enter 发送 · Shift+Enter 换行")
	stops := conv.Running && !hasDraft
	disabled := sending || stopping || (!hasDraft && !stops)
	if stops {
		icon, label, hint = stopIcon, tr("停止回合"), tr("停止当前回合")
	} else if conv.Running {
		hint = tr("Enter 发送到当前回合 · Ctrl+Enter 排到下一回合")
	}
	button := desktopIconButton(c, icon, label, 33, 33).Tooltip(hint).Radius(11).Disabled(disabled)
	if !disabled {
		button.Background(workbenchColors(c).accent).TextColor(ui.Hex("#ffffff"))
		if button.Hovered() {
			button.Background(ui.Hex("#5147ad"))
		}
	}
	if button.Clicked() {
		if stops {
			stop()
		} else {
			a.sendComposer(conv, false)
		}
		return true
	}
	return false
}
