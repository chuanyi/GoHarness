package main

import (
	"encoding/json"
	"strings"

	"go-harness/core/shell"
)

// Keep unrecognized fields visible. They may change what the tool does.
type approvalPreview struct {
	title, location, detail string
	escalationReason        string
}

func previewApproval(tool, raw, cwd string) approvalPreview {
	fallback := approvalPreview{title: tr("工具需要批准 · ") + tool}
	if cwd != "" {
		fallback.location = tr("所属工作区 · ") + cwd
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return fallback
	}
	take := func(key string) (string, bool) {
		var s string
		v := fields[key]
		if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &s) != nil {
			return "", false
		}
		delete(fields, key)
		return s, true
	}
	p := fallback
	var body string
	switch tool {
	case "bash", "pwsh", "powershell", "cmd", "shell":
		command, ok := take("command")
		if !ok || strings.TrimSpace(command) == "" {
			return fallback
		}
		p.title = tr("运行命令 · ") + tool
		dir, _ := take("workdir")
		if cwd != "" {
			p.location = tr("工作目录 · ") + shell.CanonicalWorkdir(dir, cwd)
		} else if dir != "" {
			p.location = tr("指定目录 · ") + dir
		}
		body = command
	case "write", "edit", "read":
		path, ok := take("file_path")
		if !ok || strings.TrimSpace(path) == "" {
			return fallback
		}
		switch tool {
		case "write":
			content, ok := take("content")
			if !ok {
				return fallback
			}
			if content == "" {
				content = tr("（空文件）")
			}
			p.title = tr("写入文件 · ") + path
			body = content
		case "edit":
			old, ok := take("old_string")
			next, okNext := take("new_string")
			if !ok || !okNext {
				return fallback
			}
			p.title = tr("修改文件 · ") + path
			body = "−  " + strings.ReplaceAll(old, "\n", "\n−  ") + "\n+  " + strings.ReplaceAll(next, "\n", "\n+  ")
		case "read":
			p.title = tr("读取文件 · ") + path
			body = path
		}
	case "permission_preset":
		preset, ok := take("preset")
		if !ok || preset == "" {
			return fallback
		}
		p.title = tr("更改会话权限")
		body = preset
	default:
		return fallback
	}
	var lines []string
	mode, _ := take("sandbox_permissions")
	why, _ := take("justification")
	if mode != "" {
		lines = append(lines, tr("申请权限 · ")+mode)
		if why != "" {
			p.escalationReason = "escalate sandbox to " + mode + ": " + why
		}
	}
	if why != "" {
		lines = append(lines, tr("申请理由 · ")+why)
	}
	if desc, ok := take("description"); ok && desc != "" {
		lines = append(lines, tr("说明 · ")+desc)
	}
	for _, flag := range []struct{ key, label string }{{"replace_all", tr("替换所有匹配项")}, {"run_in_background", tr("在后台运行")}} {
		if string(fields[flag.key]) == "true" {
			lines = append(lines, flag.label)
			delete(fields, flag.key)
		}
	}
	if len(fields) != 0 {
		extra, _ := json.Marshal(fields)
		lines = append(lines, string(extra))
	}
	p.detail = strings.Join(append(lines, body), "\n")
	return p
}
