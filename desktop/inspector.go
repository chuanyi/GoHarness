package main

import "github.com/egoist/mygo/ui"

type inspectorTab string

const (
	inspectorFiles   inspectorTab = "文件"
	inspectorChanges inspectorTab = "变更"
	inspectorShell   inspectorTab = "终端"
)

func (tab inspectorTab) label() string {
	// English distinguishes the Files pane from the File menu.
	if tab == inspectorFiles && useEnglish.Load() {
		return "Files"
	}
	return tr(string(tab))
}

func (a *desktop) activeInspectorTab() inspectorTab {
	if a.inspectorTab == "" {
		return inspectorFiles
	}
	return a.inspectorTab
}

func (a *desktop) showInspector(tab inspectorTab) {
	if !a.inspector || a.activeInspectorTab() != tab {
		a.thread.HoldPlace()
	}
	if a.activeInspectorTab() != tab {
		a.hideShell()
	}
	a.inspector, a.inspectorTab = true, tab
}

func (a *desktop) closeInspector() {
	a.thread.HoldPlace()
	a.hideShell()
	a.inspector, a.inspectorFocus = false, true
}

func (a *desktop) toggleInspector() {
	if a.inspector {
		a.closeInspector()
		return
	}
	tab := a.activeInspectorTab()
	a.showInspector(tab)
	if tab == inspectorFiles {
		a.refreshFileDirectory()
	}
}

func (a *desktop) canUseInspectorTab(tab inspectorTab) bool {
	switch tab {
	case inspectorFiles:
		return a.hasCapability("workspaceFiles.list")
	case inspectorChanges:
		return a.changes != nil
	case inspectorShell:
		return a.hasCapability("terminal/create")
	}
	return true
}

func (a *desktop) renderInspector(c *ui.Context, maxWidth float32, resizable bool) {
	if resizable {
		resizeDivider(c.Key("inspector divider"), &a.inspectorWidth, 300, maxWidth, true)
	}
	ui.Column(c).Width(min(a.inspectorWidth, maxWidth)).Shrink(0).FillHeight().
		BorderWidth(0, 0, 0, 1).BorderColor(c.Theme().Border).Children(func() {
		ui.Row(c).Height(sessionHeaderHeight).Shrink(0).FillWidth().AlignItems(ui.Center).PaddingX(7).Gap(1).
			BorderWidth(0, 0, 1, 0).BorderColor(c.Theme().Border).Children(func() {
			ui.Row(c).Role(ui.RoleTabList).Label(tr("检查区页签")).AlignItems(ui.Center).Gap(1).Children(func() {
				for _, tab := range []inspectorTab{inspectorFiles, inspectorChanges, inspectorShell} {
					active := tab == a.activeInspectorTab()
					b := ghost(c.Key(tab), tab.label()).Role(ui.RoleTab).AccessSelected(active).
						FontSize(13).Height(30).PaddingX(8).Disabled(!a.canUseInspectorTab(tab))
					if tab == inspectorShell {
						b.Tooltip(tr("终端  Ctrl+`"))
					}
					if active {
						b.Background(workbenchColors(c).selected).TextColor(workbenchColors(c).accent).FontWeight(650)
					}
					if b.Clicked() {
						b.Focus()
						if tab == inspectorShell {
							a.showTerminal()
						} else {
							a.showInspector(tab)
							if tab == inspectorFiles {
								a.refreshFileDirectory()
							}
						}
					}
				}
			})
			ui.Spacer(c)
			if desktopIconButton(c, closeIcon, tr("关闭检查区"), 28, 30).Clicked() {
				a.closeInspector()
			}
		})
		conv := a.conversation()
		if !a.inspector || conv == nil || conv.Header.ID == "" {
			return
		}
		tab := a.activeInspectorTab()
		if !a.canUseInspectorTab(tab) {
			ui.Text(c, tr("当前连接未提供此功能")).Padding(14)
			return
		}
		switch tab {
		case inspectorFiles:
			if a.preview == nil {
				a.showFile(conv.ID, ".", true)
			}
			if p := a.preview; p != nil && c.WindowActive() &&
				(a.visiblePreview != p || p.checkedSeq != conv.ChangeSeq || p.checkedFailure != conv.ChangeFailureTurn) {
				a.visiblePreview = p
				p.checkedSeq, p.checkedFailure = conv.ChangeSeq, conv.ChangeFailureTurn
				if !p.directory && !p.loading {
					a.readFile(conv.ID, p, true)
				}
			}
			a.filePanel(c.Key("files").Key(conv.ID), a.preview)
		case inspectorChanges:
			if a.review == nil && conv.ChangeSeq > 0 {
				a.openChanges(conv.ID, conv.ChangeSeq)
			}
			if a.review == nil {
				if conv.ChangeFailureTurn > 0 {
					a.captureNotice(c, conv.ChangeFailureTurn)
				} else {
					ui.Text(c, tr("暂无文件变更")).Padding(14)
				}
				return
			}
			a.changePanel(c.Key("changes"), a.review)
		case inspectorShell:
			a.renderShell(c.Key("shell"), conv.ID)
		}
	})
}
