package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"go-harness/tui/client"
)

const sessionHeaderHeight = 53

func small(c *ui.Context, text string) {
	ui.Text(c, text).FontSize(12).TextColor(c.Theme().TextMuted)
}

func ghost(c *ui.Context, text string) ui.Element {
	return ui.Button(c, text).Background(ui.Transparent).BorderWidth(0).Radius(8)
}

func (a *desktop) view(c *ui.Context) {
	a.editorShortcuts, a.menuOpen = false, false
	a.pruneQuestionDrafts()
	c.SetMenuPresentation(ui.PopoverMenus)
	width, _ := c.Size()
	narrow := width < 1060
	c.OnWindowShortcut(ui.Ctrl|ui.Shift, ui.KeyF, a.openBodyFind)
	c.OnWindowShortcut(ui.Ctrl, ui.KeyF, func() {
		if !a.modalOpen() && !a.shellInputFocused {
			a.openSearch()
		}
	})
	if a.find != nil && !a.modalOpen() && !a.shellInputFocused && !c.FocusTakesText() {
		c.OnWindowShortcut(0, ui.KeyEscape, func() { a.closeBodyFind(true) })
	} else if narrow && a.inspector && a.child == nil && !a.modalOpen() && !a.shellInputFocused && !a.references.open && !a.slash.open && !c.FocusTakesText() {
		c.OnWindowShortcut(0, ui.KeyEscape, a.closeInspector)
	}
	palette := workbenchColors(c)
	root := ui.Column(c).Fill().Background(palette.frame)
	a.cancelComposerOnInteraction(c, root)
	root.Children(func() {
		a.titlebar(c)
		ui.Row(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
			workspaceWidth := width
			if a.sidebar {
				a.navigation(c)
				resizeDivider(c.Key("navigation divider"), &a.sidebarWidth, 190, 312, false)
				workspaceWidth -= a.sidebarWidth + desktopDividerWidth + 1
			}
			workspace := ui.Row(c.Key("workspace")).Grow(1).MinWidth(0).FillHeight().
				Background(palette.canvas).BorderWidth(1, 0, 0, 0).BorderColor(c.Theme().Border)
			if a.sidebar {
				workspace.Radius(10, 0, 0, 0).BorderWidth(1, 0, 0, 1)
			}
			workspace.Children(func() {
				inspectorVisible := a.child == nil && a.inspector && a.focusID != ""
				inspectorMaxWidth := workspaceWidth - 435 - desktopDividerWidth
				if narrow {
					inspectorMaxWidth = 355
				}
				ui.Column(c.Key("conversation")).Grow(1).MinWidth(0).FillHeight().Children(func() {
					a.header(c)
					if a.child != nil {
						a.childThread(c, workspaceWidth)
						return
					}
					conv := a.conversation()
					if conv == nil || conv.Header.ID == "" {
						a.welcome(c)
						return
					}
					ui.Column(c.Key("transcript area")).Grow(1).MinHeight(0).FillWidth().Children(func() {
						availableWidth := workspaceWidth
						if inspectorVisible {
							availableWidth -= min(a.inspectorWidth, inspectorMaxWidth)
							if !narrow {
								availableWidth -= desktopDividerWidth
							}
						}
						a.transcript(c, conv, availableWidth)
						if a.workDetailsOpen {
							a.renderWorkDetails(c.Key("work details"), conv, availableWidth)
						}
					})
					a.composer(c, conv)
				})
				if !inspectorVisible || a.activeInspectorTab() != inspectorFiles || !c.WindowActive() {
					a.visiblePreview = nil
				}
				if inspectorVisible {
					a.renderInspector(c.Key("inspector"), inspectorMaxWidth, !narrow)
				}
			})
		})
	})
	a.renderProjectDialog(c)
	a.renderRename(c)
	a.renderGoalEditor(c)
	a.renderSchedules(c)
	if a.connection != nil {
		a.renderConnection(c)
	} else {
		a.renderSystemSettings(c)
	}
	a.renderHelp(c)
	a.renderAttachmentPreview(c)
	a.workbenchShortcuts(c)
}

func (a *desktop) modalOpen() bool {
	return a.connection != nil || (a.attachmentPreview != nil && a.attachmentPreview.open) || a.renameOpen || a.about || a.shortcuts || (a.projectDialog != nil && a.projectDialog.open) || (a.goalEdit != nil && a.goalEdit.open) || (a.schedules != nil && a.schedules.open) || (a.systemSettings != nil && a.systemSettings.open)
}

func (a *desktop) header(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Height(sessionHeaderHeight).Shrink(0).Padding(6, 16).AlignItems(ui.Center).Gap(8).Children(func() {
		title := tr("新会话")
		conv := a.conversation()
		if conv != nil && conv.Title != "" {
			title = conv.Title
		}
		if child := a.child; child != nil {
			if desktopIconButton(c, backIcon, tr("返回主会话"), 27, 30).Clicked() {
				a.attach(a.focusID, a.focusPath)
			}
			a.sessionBreadcrumb(c, childName(child.ref))
			a.earlierButton(c)
			return
		}
		a.sessionBreadcrumb(c, title)
		if a.find == nil {
			a.earlierButton(c)
		}
		if conv != nil && conv.Header.ID != "" && desktopIconButton(c.Key("find body"), searchIcon, tr("查找正文 (Ctrl+Shift+F)"), 32, 32).Disabled(a.restoreAnchor != "").Clicked() {
			a.openBodyFind()
		}
		if conv != nil && conv.Header.ID != "" {
			desktopIconButton(c.Key("session actions"), sessionActionsIcon, tr("会话操作"), 32, 32).
				TextColor(t.Text).PopoverMenuButton(func(m *ui.Menu) {
				a.menuOpen = true
				a.sessionMenu(m, conv.ID, title, conv.Running)
				if conv.Running && m.Item(tr("停止回合")).Disabled(a.stopping[conv.ID]).Chosen() {
					a.stopTurn(conv)
				}
				if a.hasCapability("schedule/catalog") && m.Item(tr("会话调度")).Chosen() {
					a.openSchedules(conv.ID)
				}
			})
			label := tr("显示工作详情")
			if a.workDetailsOpen {
				label = tr("隐藏工作详情")
			}
			details := desktopIconButton(c.Key("toggle work details"), workDetailsIcon, label, 32, 32).TextColor(t.Text)
			if a.workDetailsOpen {
				details.Background(workbenchColors(c).selected).TextColor(workbenchColors(c).accent)
			}
			if details.Clicked() {
				a.workDetailsOpen = !a.workDetailsOpen
				if !a.workDetailsOpen {
					a.closeJobLog()
				}
			}
		}
		openable := a.inspector || (conv != nil && conv.Header.ID != "")
		label := tr("打开检查区")
		if a.inspector {
			label = tr("收起检查区")
		}
		toggle := desktopIconButton(c, inspectorIcon, label, 32, 32).Disabled(!openable)
		if a.inspectorFocus && openable {
			toggle.Focus()
			a.inspectorFocus = false
		}
		if toggle.Clicked() {
			a.toggleInspector()
		}
	})
}

func (a *desktop) sessionBreadcrumb(c *ui.Context, title string) {
	t := c.Theme()
	ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(8).Children(func() {
		ui.Icon(c, folderIcon).Size(16, 16).Shrink(0).TextColor(t.TextMuted)
		if a.focusPath != "" {
			ui.Text(c, a.projectLabel(a.focusPath)).MinWidth(0).MaxWidthPercent(40).
				MaxLines(1).Ellipsis("…").FontSize(13).TextColor(t.TextMuted).Tooltip(a.focusPath)
			ui.Text(c, "/").Shrink(0).TextColor(t.TextMuted)
		}
		ui.Text(c, title).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").FontWeight(650).Tooltip(title)
	})
}

func (a *desktop) welcome(c *ui.Context) {
	ui.Column(c).Grow(1).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Padding(30).Gap(12).Children(func() {
		switch {
		case a.starting:
			ui.Text(c, tr("正在启动 Harness…")).FontSize(21)
		case a.store == nil:
			ui.Text(c, tr("无法启动 Harness")).FontSize(21)
			ui.Text(c, a.status).Selectable()
		case a.creating:
			ui.Text(c, tr("正在创建会话…")).FontSize(21)
		case a.focusID != "":
			if err := a.store.FollowError; err != nil {
				ui.Text(c, tr("无法打开会话")).FontSize(21)
				ui.Text(c, followErrorText(err)).Selectable()
				if ui.PrimaryButton(c, tr("重试")).Clicked() {
					a.attach(a.focusID, a.focusPath)
				}
			} else {
				ui.Text(c, tr("正在打开会话…")).FontSize(21)
			}
		default:
			ui.Text(c, tr("开始一项工作")).FontSize(29).FontWeight(650)
			if a.showConnect && ui.Button(c, tr("尚未连接模型 · 连接模型")).Clicked() {
				a.openConnection()
			}
			if a.status != "" || a.store.Status != "" {
				small(c, strings.TrimSpace(a.status+" "+a.store.Status))
			}
			path := a.newChatPath()
			if path != "" && ui.PrimaryButton(c, a.newChatLabel(path)).Tooltip(a.newChatLabel(path)+"  Ctrl+N").Disabled(a.creating).Clicked() {
				a.create(path)
			}
			if ghost(c, tr("打开项目文件夹")).Clicked() {
				a.pickFolder()
			}
		}
	})
}

func followErrorText(err error) string {
	var remote *client.RemoteError
	if errors.As(err, &remote) {
		switch remote.Code {
		case "session/not-found":
			return tr("找不到该会话。")
		case "session/open-timeout":
			return tr("等待会话记录超时。")
		case "session/follow-ended":
			return tr("会话连接已中断。")
		}
	}
	return err.Error()
}

const messageWidth = 714

func (a *desktop) transcript(c *ui.Context, conv *client.Conversation, width float32) {
	rows := a.transcriptRows(conv)
	count := len(rows)
	restoring := a.restoreAnchor != ""
	previous := a.thread
	a.restoreThread(conv, rows)
	restored := previous != a.thread
	if a.find != nil {
		a.findBar(c, conv, rows, width)
	}
	if count == 0 {
		ui.Column(c).Grow(1).FillWidth().Justify(ui.Center).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, tr("接下来做什么？")).FontSize(28).FontWeight(650)
			small(c, a.focusPath)
		})
		return
	}
	first, last := a.thread.Visible()
	showLatest := last >= first && !a.thread.AtEnd()
	// A paged restore may still report the previous layout's end until ScrollTo runs.
	if last >= first && (!restoring || restored) {
		a.latest.observe(conv, !showLatest)
	}
	a.thread.Key = func(i int) any { return rows[i].key() }
	// Let MyGo follow the first visible key when older pages prepend rows.
	a.thread.FollowEnd = true
	a.thread.KeepAnchorVisible = true
	if a.holdTurnPlace {
		a.thread.HoldPlace()
		a.holdTurnPlace = false
	}
	// Keep a clear gutter for the button, including while hidden, so
	// changing its state cannot rewrap a message or move the scrollbar.
	left, right := float32(28), float32(28)
	if width < messageWidth+112 {
		left, right = 16, 56
	}
	list := a.thread
	if a.find != nil {
		list = &a.find.list
		list.Key = a.thread.Key
		showLatest = false
	}
	ui.List(c.Key(list), list, count, func(i int) {
		item := rows[i]
		row := ui.Column(c.Key(item.key())).FillWidth().MaxWidth(messageWidth).AlignSelf(ui.Center).Gap(5)
		if i > 0 {
			previousWasProcess := rows[i-1].isProcess()
			if previousWasProcess && item.item != nil && item.item.Kind == client.ItemAssistant {
				row.Padding(19, 0, 0)
			} else if !previousWasProcess || !item.isProcess() {
				row.Padding(14, 0, 0)
			}
		}
		if a.find != nil && a.find.active != "" && a.find.active == item.key() {
			row.Background(workbenchColors(c).accent.Mix(c.Theme().Background, 0.92)).Radius(9)
		}
		row.Children(func() {
			if item.group != nil {
				a.renderTurnGroup(c, item.group)
			} else {
				a.message(c, item.item, restored)
			}
			if len(item.children) > 0 {
				a.inlineChildren(c, conv, item.children)
			}
		})
	}).Grow(1).Padding(20, right, 20, left).Gap(3).Children(func() {
		if showLatest {
			a.jumpLatest(c, width)
		}
	})
}

func (a *desktop) earlierButton(c *ui.Context) {
	if !a.more {
		return
	}
	label := tr("加载更早消息")
	if a.paging {
		label = tr("加载中…")
	}
	if ghost(c.Key("earlier"), label).FontSize(13).Disabled(a.paging).Clicked() {
		a.loadEarlier()
	}
}

const messageFontSize = 15

func conversationTheme(t *ui.Theme) *markdown.Theme {
	th := &markdown.Theme{
		FontSize: messageFontSize, LineHeight: 1.5,
		BlockSpacing: .8, ItemSpacing: .36, ListIndent: 1.7,
		// MyGo shares CodeSize between spans and fenced code.
		CodeSize: .92, CodeLineHeight: 1.45,
		CodeBlockPadding: 1, CodeBlockRadius: 10,
		TableMaxColumn: 18,
	}
	for i, size := range [...]float32{1.45, 1.28, 1.13, 1} {
		th.Headings[i] = markdown.HeadingStyle{Size: size, Color: t.Text, Top: 1.12, Bottom: .48}
	}
	if t.Dark {
		th.CodeBlockBackground = ui.Hex("#20232a")
		th.Code, th.CodeBackground = ui.Hex("#d2c9ff"), ui.Hex("#39364b")
	} else {
		th.CodeBlockBackground = ui.Hex("#f6f8fb")
		th.Text, th.Strong = ui.Hex("#252832"), ui.Hex("#141620")
		th.Code, th.CodeBackground = ui.Hex("#493984"), ui.Hex("#f0eef8")
		th.Muted, th.QuoteText = ui.Hex("#525d70"), ui.Hex("#525d70")
	}
	return th
}

func conversationMarkdown(t *ui.Theme) *markdown.Options {
	th := conversationTheme(t)
	return &markdown.Options{
		Theme: th,
		CodeBlock: func(c *ui.Context, b *markdown.CodeBlockView) {
			lang := b.Language
			if lang == "" {
				lang = "text"
			}
			box := ui.Column(c).Direction(ui.LeftToRight).AlignSelf(ui.Stretch).Clip().
				Background(th.CodeBlockBackground).Border(1, t.Border).Radius(th.CodeBlockRadius).
				Role(ui.RoleGroup).Label(tr("代码，") + lang)
			box.Children(func() {
				ui.Row(c).AlignItems(ui.Center).Padding(4, 7, 4, th.FontSize*th.CodeBlockPadding).
					Background(t.Text.Alpha(.035)).Children(func() {
					ui.Text(c, lang).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("…").Tooltip(lang).
						FontSize(12).FontWeight(600).TextColor(t.TextMuted).Unselectable()
					copyButton := b.CopyButton(c).Shrink(0).Padding(5, 10).Gap(6).Radius(6).
						Label(tr("复制代码")).Tooltip(tr("复制代码")).FocusRing(true)
					switch {
					case copyButton.Pressed():
						copyButton.Background(t.Accent.Alpha(.22))
					case !b.Open && (copyButton.Hovered() || copyButton.FocusVisible()):
						copyButton.Background(t.Accent.Alpha(.12))
					}
				})
				// The code padding leaves room for the native overflow thumb.
				b.Body(c).KeepScrollbars(true).ScrollbarStyle(ui.ScrollbarStyle{
					ThumbWidth: 5, TrackWidth: 11, Thumb: t.Text.Alpha(.27), Hover: t.Text.Alpha(.45), Active: t.Accent,
				})
			})
		},
	}
}

func (a *desktop) message(c *ui.Context, it *client.Item, restored bool) {
	t := c.Theme()
	switch it.Kind {
	case client.ItemUser:
		bubble := ui.Hex("#eeebfb")
		if t.Dark {
			bubble = ui.Hex("#343047")
		}
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			ui.Column(c).MaxWidth(600).Padding(10, 16).Gap(4).Radius(15).Background(bubble).Children(func() {
				if it.Text != "" {
					// Select a source range so spaces at soft wraps survive copying.
					// Keep attachments and reference buttons outside that range.
					ui.Column(c).Selectable().Children(func() {
						el := ui.Text(c, it.Text).FontSize(messageFontSize).LineHeight(1.4)
						a.find.decorate(t, it.Key, el, 0, -1)
					})
				}
				for _, name := range it.Attachments {
					small(c, tr("附件 · ")+name)
				}
				if a.child != nil {
					return
				}
				for _, path := range referencedPaths(it.Text) {
					if ghost(c, "@"+path).Justify(ui.Start).Clicked() {
						a.showFile(a.focusID, path, strings.HasSuffix(path, "/"))
					}
				}
			})
		})
	case client.ItemAssistant:
		options := conversationMarkdown(t)
		if f := a.find; f != nil && len(f.cache[it.Key].ranges) > 0 {
			options.DecorateText = func(el ui.Element, block, line int) { f.decorate(t, it.Key, el, block, line) }
			if it.Streaming {
				options.Reveal = &markdown.Reveal{Unit: markdown.AtOnce}
			}
		}
		if a.child == nil {
			options.OnLink = func(dest string) {
				if strings.HasPrefix(dest, "#") {
					a.messageAnchorKey, a.messageAnchor = it.Key, dest
					return
				}
				a.openPreviewLink(c, "", dest)
			}
			if a.messageAnchorKey == it.Key {
				options.Anchor = a.messageAnchor
			}
		}
		if it.Streaming {
			// Replaying the reveal from zero would clamp the saved position
			// to the end of a temporarily short reply.
			if restored {
				options.Reveal = &markdown.Reveal{Unit: markdown.AtOnce}
			}
			markdown.Stream(c, it.Text, options)
		} else {
			markdown.View(c, it.Text, options)
		}
	case client.ItemThinking, client.ItemTool, client.ItemCommand:
		a.renderProcessMessage(c, it)
	case client.ItemChanges:
		if a.child == nil && a.changes != nil {
			a.renderChangeCard(c, it)
		}
	case client.ItemDeliverables:
		if a.child == nil {
			a.renderDeliverables(c, it)
		}
	case client.ItemError:
		ui.Text(c, it.Text).Selectable().TextColor(t.Danger).FontSize(13)
		if a.child == nil && ghost(c, tr("连接模型")).Clicked() {
			a.openConnection()
		}
	default:
		ui.Text(c, it.Text).Selectable().FontSize(13).TextColor(t.TextMuted)
	}
}

func (a *desktop) composer(c *ui.Context, conv *client.Conversation) {
	t := c.Theme()
	ui.Column(c).FillWidth().MaxWidth(758).AlignSelf(ui.Center).Padding(5, 22, 14, 22).Gap(7).Children(func() {
		if ask := a.activeAsk(); ask != nil {
			a.interaction(c, ask)
		}
		if a.child == nil && len(conv.Held) > 0 {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				label := fmt.Sprintf(tr("未发送 · %d 条，待确认  %s"), len(conv.Held), conv.HeldPreview())
				ui.Text(c, label).FontSize(13).SingleLine().Ellipsis("…").MinWidth(0).Grow(1).Tooltip(label)
				if ui.Button(c, tr("确认发至 ")+conv.Model.Label()).Clicked() {
					a.store.ResolveHeld(true)
				}
				if ui.Button(c, tr("丢弃此条")).Clicked() {
					a.store.ResolveHeld(false)
				}
			})
		}
		if len(conv.Queued) != 0 {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				small(c, fmt.Sprintf(tr("队列 · %d 条  %s"), len(conv.Queued), ellipsis(conv.Queued[0], 48)))
				if a.child == nil && !conv.Running && conv.QueueHead != "" && ui.Button(c, tr("继续队列")).Clicked() {
					a.store.ResumeQueue()
				}
			})
		}
		// Keep editor identity when approval and queue rows appear or disappear.
		card := ui.Column(c.Key("composer card")).FillWidth().Padding(10, 11, 8).Gap(5).Radius(19).
			Border(1, t.Border).Background(t.Background).
			Shadow(0, 2, 10, 0, ui.RGBA(0, 0, 0, 0.06))
		if !a.sending[conv.ID] && !a.modalOpen() {
			if card.FileDragOver() {
				card.Border(1, t.Accent).Background(t.Accent.Alpha(.12))
			}
			a.addFiles(conv.ID, card.DroppedFiles())
		}
		card.Children(func() {
			a.attachmentCards(c, conv.ID)
			width, _ := c.Size()
			input := ui.TextArea(c.Key(conv.ID), &a.input).Lines(1, 6).MinHeight(39).FillWidth().
				Padding(6, 5).FontSize(15).FixedLineHeight(22).Label(tr("消息输入")).
				Placeholder(tr("描述任务，或输入 @ 引用文件、/ 选择命令或技能")).Background(ui.Transparent).BorderWidth(0).
				OnPaste(func(text string) bool { return a.pasteImage(conv.ID, text) }).
				OnTextKey(func(k ui.TextKey) bool {
					if a.references.open && a.references.composing {
						// Native IME processing precedes OnTextKey. A residual
						// confirmation must not choose a file or submit a prompt.
						return k.Key == ui.KeyEnter || k.Key == ui.KeyTab
					}
					if a.slashKey(conv.ID, k) || a.referenceKey(conv.ID, k) {
						return true
					}
					if width < 1060 && a.inspector && k.Key == ui.KeyEscape && k.Mods == 0 {
						a.closeInspector()
						return true
					}
					if a.references.open && k.Key == ui.KeyEnter && k.Mods == ui.Ctrl {
						return true
					}
					return a.composerKey(k, conv, &a.input)
				})

			a.composerComposing = input.Composing()
			a.configureSlash(c, input, conv.ID)
			a.configureReferences(c, input, conv.ID)
			a.trackDraft()
			a.restoreComposer(c, conv.ID, input)
			a.shortcutEditor(input)
			if input.Focused() && !a.modalOpen() && !card.FileDragOver() {
				card.Border(1, t.Border.Mix(workbenchColors(c).accent, 0.56))
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(5).Children(func() {
				if desktopIconButton(c, addAttachmentIcon, tr("添加附件"), 32, 32).KeepFocus().
					Tooltip(tr("选择文件，或将文件拖到输入框")).Disabled(a.sending[conv.ID]).Clicked() {
					a.pickAttachments(conv.ID)
				}
				a.permissions(c, conv)
				ui.Spacer(c).MinWidth(0)
				a.contextMeter(c.Key("context meter"), card, conv)
				a.composerModels(c, conv)
				hasDraft := strings.TrimSpace(a.input) != "" || len(a.attachments[conv.ID]) > 0
				if a.composerAction(c, conv, hasDraft, a.sending[conv.ID], a.stopping[conv.ID], func() { a.stopTurn(conv) }) {
					a.pendingComposer = &composerRequest{id: conv.ID}
				}
			})
		})
		status := strings.TrimSpace(a.status + " " + a.store.Status)
		if failure := a.submissionErrors[conv.ID]; a.child == nil && failure != "" {
			small(c, failure)
			if ghost(c, tr("连接模型")).Clicked() {
				a.openConnection()
			}
		}
		if status != "" {
			small(c, status)
		} else if state, next := a.composerState(conv, c.Now()); state != "" {
			if next > 0 {
				c.After(next)
			}
			small(c, state)
		}
	})
}

func (a *desktop) renderWorkDetails(c *ui.Context, conv *client.Conversation, availableWidth float32) {
	const inset = 12
	ui.Column(c).Absolute().Top(8).Right(inset).Bottom(inset).
		Width(min(340, availableWidth-2*inset)).Radius(12).
		Background(workbenchColors(c).canvas).Border(1, c.Theme().Border).
		Shadow(0, 3, 14, 0, ui.RGBA(0, 0, 0, 0.14)).Children(func() {
		ui.Text(c, tr("工作详情")).FontWeight(650).Padding(12, 16).
			BorderWidth(0, 0, 1, 0).BorderColor(c.Theme().Border)
		a.details(c, conv)
	})
}

func (a *desktop) details(c *ui.Context, conv *client.Conversation) {
	ui.Scroll(c).Grow(1).MinHeight(0).FillWidth().Padding(12, 16).Children(func() {
		ui.Column(c).FillWidth().Gap(12).Children(func() {
			a.goalDetails(c, conv)
			workSection(c, func() { workTodos(c, conv.Todos) })
			workSection(c, func() { a.workChildren(c, conv) })
			if a.hasCapability("job/follow") {
				workSection(c, func() { a.renderJobs(c, conv.ID) })
			}
			workSection(c, func() {
				ui.Text(c, tr("工作目录")).FontWeight(650)
				ui.Text(c, a.focusPath).Selectable().FillWidth().Font("Consolas").FontSize(12)
				if label := contextDetail(conv); label != "" {
					small(c, label)
				}
			})
		})
	})
}

func workSection(c *ui.Context, content func()) {
	ui.Column(c).FillWidth().Gap(7).Padding(10, 0, 0, 0).
		BorderWidth(1, 0, 0, 0).BorderColor(c.Theme().Border).Children(content)
}

func workTodos(c *ui.Context, todos []client.Todo) {
	done := 0
	for _, todo := range todos {
		if todo.Status == "completed" {
			done++
		}
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
		ui.Text(c, tr("执行清单")).Grow(1).FontWeight(650)
		if len(todos) != 0 {
			small(c, fmt.Sprintf("%d / %d", done, len(todos)))
		}
	})
	if len(todos) == 0 {
		small(c, tr("暂无待办事项"))
		return
	}
	ui.Progress(c, float64(done)/float64(len(todos))).Label(tr("执行清单进度")).FillWidth().Height(4)
	for _, todo := range todos {
		mark, status, color := "○", tr("待处理"), c.Theme().TextMuted
		switch todo.Status {
		case "completed":
			mark, status, color = "✓", tr("已完成"), c.Theme().Success
		case "in_progress":
			mark, status, color = "◐", tr("进行中"), workbenchColors(c).accent
		}
		ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(7).Description(status).Children(func() {
			ui.Text(c, mark).Width(14).Shrink(0).TextColor(color)
			ui.Text(c, todo.Content).Grow(1).MinWidth(0).FontSize(13)
		})
	}
}

func ellipsis(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// The projection can outlive its route or a replaced message span.
func contextValues(conv *client.Conversation) (used, window int) {
	p := conv.Context
	selected := conv.ModelOverride
	if selected.Model == "" {
		selected = conv.Model
	}
	if conv.ContextRoute.Model == "" || (selected.Model != "" && (selected.Model != conv.ContextRoute.Model ||
		(selected.Provider != "" && selected.Provider != conv.ContextRoute.Provider))) {
		return 0, 0
	}
	known := conv.ContextInput > 0 && conv.ContextInput == p.PressureTokens && p.ProjectedTokens > 0
	if known {
		used = p.ProjectedTokens
	}
	return used, max(0, p.ContextWindow)
}

func contextDetail(conv *client.Conversation) string {
	used, window := contextValues(conv)
	switch {
	case used > 0 && window > 0:
		return fmt.Sprintf(tr("上下文估算 · %d / %d tokens"), used, window)
	case used > 0:
		return fmt.Sprintf(tr("上下文估算 · %d tokens（上限未知）"), used)
	case window > 0:
		return fmt.Sprintf(tr("上下文 · 占用未知 / %d tokens"), window)
	default:
		return ""
	}
}
