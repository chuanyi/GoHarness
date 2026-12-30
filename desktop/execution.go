package main

import (
	"encoding/json"
	"fmt"
	"time"

	"go-harness/tui/client"
	"go-harness/util/wire"
)

// composerState requests a timed frame only for the visible execution label.
func (a *desktop) composerState(conv *client.Conversation, now time.Time) (string, time.Duration) {
	if a.stopping[conv.ID] && conv.Running {
		return tr("正在停止…"), 0
	}
	if ask := a.activeAsk(); ask != nil {
		if ask.Kind == client.AskQuestion {
			return tr("等待你回答"), 0
		}
		return tr("等待你审批"), 0
	}
	switch {
	case conv.Compacting:
		return tr("正在压缩上下文…"), 0
	case a.sending[conv.ID]:
		return tr("正在提交…"), 0
	case conv.Running:
		label := executionLabel(conv.Execution())
		if conv.TurnStarted <= 0 {
			return label, 0
		}
		elapsed := now.Sub(time.UnixMilli(conv.TurnStarted))
		if elapsed < 0 {
			return label, 0
		}
		if elapsed < 3*time.Second {
			return label, 3*time.Second - elapsed
		}
		return fmt.Sprintf(tr("%s · %d 秒"), label, elapsed/time.Second), time.Second - elapsed%time.Second
	case conv.TurnOutcome == "error" || a.activity[conv.ID].failure != "":
		return tr("执行失败"), 0
	case conv.TurnOutcome == wire.Canceled:
		return tr("已停止"), 0
	default:
		return "", 0
	}
}

func executionLabel(phase client.ExecutionPhase, tool *client.ToolCall) string {
	switch phase {
	case client.WaitingForReply:
		return tr("等待回复")
	case client.Reasoning:
		return tr("思考中")
	case client.Generating:
		return tr("生成回复中")
	case client.PreparingTool:
		return tr("准备调用工具")
	case client.RunningTool:
		if tool != nil {
			switch tool.Name {
			case "pwsh", "powershell", "bash", "shell", "cmd":
				return tr("处理命令")
			case "read", "read_file":
				return tr("读取文件")
			case "write", "write_file":
				return tr("写入文件")
			case "edit", "edit_file", "apply_patch":
				return tr("编辑文件")
			case "str_replace_editor":
				var args struct{ Command string }
				if len(tool.Args) <= 8<<10 && json.Unmarshal([]byte(tool.Args), &args) == nil {
					switch args.Command {
					case "view":
						return tr("读取文件")
					case "create", "str_replace", "insert", "undo_edit":
						return tr("编辑文件")
					}
				}
			}
		}
		return tr("处理工具调用")
	default:
		return tr("处理中")
	}
}
