package main

import (
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func (a *desktop) renderDeliverables(c *ui.Context, it *client.Item) {
	id := a.focusID
	t := c.Theme()
	ui.Column(c).FillWidth().MinWidth(0).Padding(0, 10).Radius(10).Border(1, t.Border).Label(tr("交付物")).Children(func() {
		for i, file := range it.Files {
			name := filepath.Base(file.Path)
			fileType := strings.ToUpper(strings.TrimPrefix(filepath.Ext(name), "."))
			if fileType == "" {
				fileType = tr("文件")
			}
			color := deliverableTypeColor(t, fileType)
			row := ui.Row(c.Key(i)).FillWidth().MinWidth(0).AlignItems(ui.Center).Padding(9, 0).Gap(9)
			if i > 0 {
				row.BorderWidth(1, 0, 0, 0).BorderColor(t.Border)
			}
			row.Children(func() {
				ui.Row(c).Size(34, 34).Shrink(0).Radius(7).AlignItems(ui.Center).Justify(ui.Center).
					Background(color.Alpha(0.16)).Children(func() {
					ui.Icon(c, fileIcon).Size(18, 18).TextColor(color)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
					button := ui.ButtonBase(c).Label(name).Tooltip(file.Path).FillWidth().MinWidth(0).Justify(ui.Start)
					nameColor := t.Text
					if button.Hovered() {
						nameColor = t.Accent
					}
					button.Children(func() {
						ui.Text(c, name).Grow(1).MinWidth(0).FontSize(13).FontWeight(600).
							SingleLine().Ellipsis("…").TextColor(nameColor)
					})
					if button.Clicked() {
						a.showFile(id, file.Path, false)
					}
					metadata := fileType
					if description := strings.TrimSpace(file.Description); description != "" {
						metadata += " · " + description
					}
					ui.Text(c, metadata).FillWidth().MinWidth(0).FontSize(12).TextColor(t.TextMuted).
						MaxLines(2).Ellipsis("…").Tooltip(metadata)
				})
				open := ui.SplitButton(c, tr("打开文件"))
				open.Button.FontSize(12).Padding(0, 9).Height(30)
				open.Arrow.Label(tr("交付物操作")).PopoverMenuButton(func(m *ui.Menu) {
					a.menuOpen = true
					if m.Item(tr("在资源管理器中显示")).Chosen() {
						a.fileAction(id, file.Path, "reveal")
					}
					if m.Item(tr("另存为")).Chosen() {
						a.fileAction(id, file.Path, "save")
					}
				}, ui.PopoverMenuButtonOptions{At: ui.AnchorBottomEnd, Self: ui.AnchorTopEnd})
				if open.Button.Clicked() {
					a.fileAction(id, file.Path, "open")
				}
			})
		}
	})
}

func deliverableTypeColor(t *ui.Theme, fileType string) ui.Color {
	switch fileType {
	case "PDF":
		return t.Danger
	case "CSV", "XLS", "XLSX", "ODS":
		return t.Success
	case "PPT", "PPTX", "ODP":
		return t.Warning
	default:
		return t.Accent
	}
}
