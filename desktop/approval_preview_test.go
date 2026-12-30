package main

import (
	"path/filepath"
	"strings"
	"testing"

	"go-harness/tui/client"
)

func TestApprovalPreview(t *testing.T) {
	cwd := t.TempDir()
	for _, tt := range []struct{ tool, raw, title, body string }{
		{"bash", `{"command":"echo \"hello\"","workdir":"src","run_in_background":true,"timeout":45}`, "运行命令 · bash", "在后台运行\n{\"timeout\":45}\necho \"hello\""},
		{"write", `{"file_path":"说明.md","content":"第一行\n第二行"}`, "写入文件 · 说明.md", "第一行\n第二行"},
		{"write", `{"file_path":"a","content":""}`, "写入文件 · a", "（空文件）"},
		{"edit", `{"file_path":"a","old_string":"a\nb","new_string":"c","replace_all":true}`, "修改文件 · a", "替换所有匹配项\n−  a\n−  b\n+  c"},
		{"permission_preset", `{"preset":"read-only"}`, "更改会话权限", "read-only"},
		{"external", `{"command":"go test"}`, "工具需要批准 · external", ""},
		{"edit", `{"file_path":"a","old_string":"old"}`, "工具需要批准 · edit", ""},
		{"bash", `{"command":null}`, "工具需要批准 · bash", ""},
		{"write", `{"file_path":`, "工具需要批准 · write", ""},
	} {
		p := previewApproval(tt.tool, tt.raw, cwd)
		if p.title != tt.title || p.detail != tt.body {
			t.Errorf("%s: %+v", tt.raw, p)
		}
		if tt.tool == "bash" && p.detail != "" && p.location != "工作目录 · "+filepath.Join(cwd, "src") {
			t.Errorf("directory: %s", p.location)
		}
	}
}

func TestApprovalExtraPermission(t *testing.T) {
	p := previewApproval("pwsh", `{"command":"echo test","sandbox_permissions":"danger-full-access","justification":"验证目录","workdir":"src"}`, "")
	if p.detail != "申请权限 · danger-full-access\n申请理由 · 验证目录\necho test" || p.location != "指定目录 · src" || p.escalationReason != "escalate sandbox to danger-full-access: 验证目录" {
		t.Fatalf("%+v", p)
	}
}

func TestApprovalRequestIsolation(t *testing.T) {
	conv := &client.Conversation{ID: "a", Items: []*client.Item{{Tool: &client.ToolCall{CallID: "same", Args: `{"command":"history"}`}}}}
	ask := &client.Ask{AgentID: "a", EventID: "id", Approval: client.ApprovalRequest{CallID: "same", Arguments: []byte(`{"command":"requested"}`)}}
	if !strings.Contains(approvalArgs(conv, ask), "requested") {
		t.Fatal("lost request arguments")
	}
	ask.Approval.Arguments = nil
	if !strings.Contains(approvalArgs(conv, ask), "history") {
		t.Fatal("missing call fallback")
	}
	other := *ask
	other.AgentID = "child"
	if approvalArgs(conv, &other) != "" {
		t.Fatal("parent arguments leaked")
	}
	a := desktop{expandedApproval: ask, store: &client.Store{Asks: []*client.Ask{ask, &other}}}
	a.pruneQuestionDrafts()
	if a.expandedApproval != ask {
		t.Fatal("lost pending state")
	}
	a.store.Asks = []*client.Ask{&other}
	a.pruneQuestionDrafts()
	if a.expandedApproval != nil {
		t.Fatal("stale raw view")
	}
}
