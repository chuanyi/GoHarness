package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

var (
	processTerminalIcon = workbenchSVG(`<rect x="3" y="5" width="18" height="14" rx="3"/><path d="m7 9 3 3-3 3m6 0h4"/>`)
	processThinkingIcon = lineIcon("M9 5H7a2 2 0 0 0-2 2v3l-2 2 2 2v3a2 2 0 0 0 2 2h2m6-14h2a2 2 0 0 1 2 2v3l2 2-2 2v3a2 2 0 0 1-2 2h-2M12 7v10")
	processToolIcon     = lineIcon("m12 3 8 4.5v9L12 21l-8-4.5v-9L12 3Zm-8 4.5 8 4.5 8-4.5M12 12v9")
	processChevron      = lineIcon("m9 6 6 6-6 6")
)

type processMessage struct {
	icon                  *ui.SVG
	title, detailTitle    string
	path                  string
	line                  int
	command, args, output string
	status                string
	prefix                string
	failed                bool
}

func isProcessMessage(it *client.Item) bool {
	return it.Kind == client.ItemThinking || it.Kind == client.ItemCommand ||
		it.Kind == client.ItemTool && it.Tool != nil
}

func previewTool(name string) bool {
	switch name {
	case "read_image", "read", "read_file", "write", "write_file", "edit", "edit_file", "apply_patch", "str_replace_editor":
		return true
	}
	return false
}

func (a *desktop) toolProcessMessage(tool *client.ToolCall, expanded bool) processMessage {
	row := processMessage{icon: processToolIcon, title: tool.Name, detailTitle: tool.Name}
	if row.title == "" {
		row.title, row.detailTitle = tr("工具调用"), tr("工具调用")
	}
	switch tool.Status {
	case client.ToolPending:
		row.status, row.prefix = tr("准备中"), tr("正在准备 ")
	case client.ToolRunning:
		row.status, row.prefix = tr("执行中"), tr("正在执行 ")
		// A tool/call is already marked running while approval is outstanding.
		// Match the actual agent, not the parent used for sidebar badges.
		if conv := a.conversation(); conv != nil && tool.CallID != "" {
			for _, ask := range a.store.Asks {
				if ask.Kind == client.AskApproval && ask.AgentID == conv.ID && ask.Approval.CallID == tool.CallID {
					row.status, row.prefix = tr("待审批"), tr("等待审批 · ")
					break
				}
			}
		}
	case client.ToolFailed:
		row.status, row.failed = tr("失败"), true
	case client.ToolDone:
		row.status = tr("✓ 成功")
		// A successful shell invocation can still return a nonzero process exit.
		// Keep the shared tool lifecycle and turn outcome unchanged.
		if tool.Name == "bash" || tool.Name == "pwsh" {
			var result struct {
				Kind              string
				ExitCode          *int
				TimedOut, Aborted bool
			}
			if json.Unmarshal(tool.Value, &result) == nil && result.Kind == "foreground" {
				switch {
				case result.TimedOut:
					row.status, row.failed = tr("超时"), true
				case result.Aborted:
					row.status, row.failed = tr("已中止"), true
				case result.ExitCode != nil && *result.ExitCode != 0:
					row.status, row.failed = fmt.Sprintf(tr("退出码 %d"), *result.ExitCode), true
				}
			}
		}
	}
	if expanded {
		row.args, row.output = tool.Args, tool.Output
	}

	// Arguments can be incomplete while the call streams. Fall back to the
	// tool name in the summary and show the received data in the details.
	var args map[string]json.RawMessage
	if len(tool.Args) <= 8<<10 {
		_ = json.Unmarshal([]byte(tool.Args), &args)
	}
	arg := func(key string) string {
		var value string
		_ = json.Unmarshal(args[key], &value)
		return value
	}
	command := arg("command")
	switch tool.Name {
	case "pwsh", "powershell", "bash", "shell", "cmd":
		row.icon = processTerminalIcon
		switch tool.Name {
		case "pwsh", "powershell":
			row.detailTitle = "PowerShell"
		case "bash":
			row.detailTitle = "Bash"
		case "cmd":
			row.detailTitle = tr("命令提示符")
		case "shell":
			row.detailTitle = tr("终端")
		}
		if strings.TrimSpace(command) != "" {
			row.title, row.command = command, command
			if row.prefix == "" {
				row.title = tr("运行  ") + command
			}
			if expanded {
				delete(args, "command")
				row.args = ""
				if len(args) > 0 {
					formatted, err := json.MarshalIndent(args, "", "  ")
					if err == nil {
						row.args = string(formatted)
					} else {
						row.args = tool.Args
					}
				}
			}
		}
		return row
	case "glob", "grep":
		row.title = tr("查找文件")
		if tool.Name == "grep" {
			row.title = tr("搜索内容")
		}
		if pattern := arg("pattern"); strings.TrimSpace(pattern) != "" {
			row.title += "  " + pattern
		}
		if path := arg("path"); path != "" && path != "." {
			row.title += " · " + path
		}
		if include := arg("include"); tool.Name == "grep" && include != "" {
			row.title += " · " + include
		}
		return row
	case "read_image":
		row.icon, row.title = fileIcon, tr("读取图片")
	case "read", "read_file":
		row.icon, row.title = fileIcon, tr("读取文件")
	case "write", "write_file":
		row.icon, row.title = composeIcon, tr("写入文件")
	case "edit", "edit_file", "apply_patch":
		row.icon, row.title = composeIcon, tr("编辑文件")
	case "str_replace_editor":
		row.icon, row.title = composeIcon, tr("编辑文件")
		switch command {
		case "create":
			row.title = tr("创建文件")
		case "view":
			row.icon, row.title = fileIcon, tr("读取文件")
		}
	}

	if expanded && previewTool(tool.Name) {
		if len(tool.Args) > 8<<10 {
			var fields struct {
				Path     string
				FilePath string `json:"file_path"`
			}
			if json.Unmarshal([]byte(tool.Args), &fields) == nil {
				row.path = fields.FilePath
				if row.path == "" {
					row.path = fields.Path
				}
			}
			return row
		}
		row.path = arg("file_path")
		if row.path == "" {
			row.path = arg("path")
		}
		if command == "view" {
			var span []int
			if json.Unmarshal(args["view_range"], &span) == nil && len(span) == 2 {
				row.line = span[0]
			}
		} else if tool.Name == "read" || tool.Name == "read_file" {
			_ = json.Unmarshal(args["offset"], &row.line)
		}
	}
	for _, target := range []string{arg("file_path"), arg("path"), arg("url"), command} {
		if strings.TrimSpace(target) != "" {
			row.title += "  " + target
			break
		}
	}
	return row
}

func (a *desktop) renderProcessMessage(c *ui.Context, it *client.Item) {
	open := a.expanded[it.Key]
	var row processMessage
	switch it.Kind {
	case client.ItemThinking:
		row = processMessage{icon: processThinkingIcon, title: tr("思考过程")}
		if it.Streaming {
			row.title = tr("思考中...")
		}
	case client.ItemTool:
		if it.Tool == nil {
			return
		}
		row = a.toolProcessMessage(it.Tool, open)
	case client.ItemCommand:
		row = processMessage{icon: processTerminalIcon, title: it.Text, detailTitle: tr("会话命令"), command: it.Text, output: it.Detail}
		if it.Failed {
			row.status, row.failed = tr("失败"), true
		}
	}

	t := c.Theme()
	statusColor := t.TextMuted
	if row.failed {
		statusColor = t.Danger
	}
	title := ellipsis(strings.Join(strings.Fields(row.title), " "), 512)
	title = row.prefix + title
	label := title
	if row.failed {
		label += " · " + row.status
	}
	button := ui.ButtonBase(c).Label(label).Height(28).FillWidth().Padding(0, 7).Gap(7).
		AlignItems(ui.Center).Justify(ui.Start).Radius(6)
	if button.Hovered() {
		button.Background(t.SurfaceHover)
	}
	if row.command != "" {
		button.Tooltip(title)
	}
	if button.Clicked() {
		a.thread.HoldPlace()
		open = !open
		a.expanded[it.Key] = open
		if open && it.Kind == client.ItemTool {
			row = a.toolProcessMessage(it.Tool, true)
		}
	}
	button.Expanded(open).Children(func() {
		ui.Icon(c, row.icon).Size(14, 14).Shrink(0).TextColor(t.TextMuted)
		ink := t.TextMuted
		if row.prefix != "" {
			ink = t.Text
		}
		ui.Text(c, title).FontSize(13).TextColor(ink).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		if row.prefix != "" {
			ui.Text(c, "●").FontSize(10).TextColor(ink).Shrink(0)
		}
		if row.failed {
			ui.Text(c, row.status).FontSize(12).TextColor(statusColor).Shrink(0)
		}
		drawProcessChevron(c, open)
	})
	if !open {
		return
	}
	if it.Kind == client.ItemThinking {
		if strings.TrimSpace(it.Text) != "" {
			ui.Text(c, ellipsis(it.Text, 6000)).FillWidth().Padding(0, 8, 5, 28).
				Selectable().FontSize(13).LineHeight(1.45).TextColor(t.TextMuted)
		}
		return
	}

	ui.Column(c).FillWidth().MinWidth(0).Padding(9, 11).Gap(7).Radius(8).
		Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, row.detailTitle).FontSize(12).FontWeight(550).TextColor(t.TextMuted)
			if row.path != "" && a.child == nil && ghost(c, tr("打开当前文件")).Tooltip(row.path).Clicked() {
				a.inspectPath(row.path, row.line)
			}
		})
		if row.command != "" || row.args != "" || row.output != "" {
			// A line of detail is about 17 DIPs with the monospaced font below.
			ui.Scroll(c.Key("tool details")).FillWidth().MinWidth(0).MaxHeight(12 * 17).KeepScrollbars(true).Children(func() {
				ui.Column(c).FillWidth().MinWidth(0).Padding(0, 10, 0, 0).Gap(7).Children(func() {
					processDetail(c, "", row.command)
					if row.icon == processTerminalIcon && it.Kind == client.ItemTool {
						processDetail(c, tr("输出"), row.output)
						processDetail(c, tr("参数"), row.args)
					} else {
						processDetail(c, tr("参数"), row.args)
						processDetail(c, tr("结果"), row.output)
					}
				})
			})
		}
		if it.Turn > 0 || row.status != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				if it.Turn > 0 {
					small(c, fmt.Sprintf(tr("第 %d 轮"), it.Turn))
				}
				if row.status != "" {
					ui.Spacer(c)
					ui.Text(c, row.status).FontSize(12).TextColor(statusColor)
				}
			})
		}
	})
}

func drawProcessChevron(c *ui.Context, open bool) {
	rotation := float32(0)
	if open {
		rotation = 90
	}
	ui.Icon(c, processChevron).Rotate(rotation).Size(12, 12).Shrink(0).TextColor(c.Theme().TextMuted)
}

func processDetail(c *ui.Context, label, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	ui.Column(c).FillWidth().MinWidth(0).Gap(3).Children(func() {
		if label != "" {
			small(c, label)
		}
		ui.Text(c, ellipsis(text, 6000)).FillWidth().MinWidth(0).Selectable().Font("monospace").
			FontSize(12).LineHeight(1.35).TextColor(c.Theme().TextMuted)
	})
}
