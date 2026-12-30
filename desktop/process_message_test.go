package main

import (
	"go-harness/tui/client"
	"testing"
)

func TestToolProcessApprovalState(t *testing.T) {
	ask := &client.Ask{Kind: client.AskApproval, AgentID: "a", Approval: client.ApprovalRequest{CallID: "call"}}
	a := &desktop{focusID: "a", store: &client.Store{Conv: &client.Conversation{ID: "a"}, Asks: []*client.Ask{ask}}}
	tool := &client.ToolCall{Name: "bash", CallID: "call", Status: client.ToolRunning, Args: `{"command":"echo example"}`}
	check := func(status, prefix string) {
		t.Helper()
		for _, expanded := range []bool{false, true} {
			row := a.toolProcessMessage(tool, expanded)
			wantTitle := "echo example"
			if status == "失败" {
				wantTitle = "运行  echo example"
			}
			if row.status != status || row.prefix != prefix || row.title != wantTitle {
				t.Fatalf("expanded=%v got %+v, want %q %q", expanded, row, status, prefix)
			}
		}
	}
	check("待审批", "等待审批 · ")
	ask.AgentID = "b"
	check("执行中", "正在执行 ")
	ask.AgentID = "a"
	ask.Approval.CallID = "other"
	check("执行中", "正在执行 ")
	ask.Approval.CallID = "call"
	tool.Status = client.ToolPending
	check("准备中", "正在准备 ")
	tool.Status = client.ToolFailed
	check("失败", "")
	tool.Status = client.ToolRunning
	a.store.Asks = nil
	check("执行中", "正在执行 ")
}

func TestProcessShellExit(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"bash", `{"kind":"foreground","exitCode":1}`, "退出码 1"},
		{"pwsh", `{"kind":"foreground","exitCode":2}`, "退出码 2"},
		{"bash", `{"kind":"foreground","exitCode":0}`, "✓ 成功"},
		{"bash", `{"kind":"foreground","aborted":true,"exitCode":1}`, "已中止"},
		{"bash", `{"kind":"foreground","timedOut":true}`, "超时"},
		{"bash", `{"kind":"background","exitCode":1}`, "✓ 成功"},
		{"other", `{"kind":"foreground","exitCode":1}`, "✓ 成功"},
	} {
		tool := &client.ToolCall{Name: tc.name, Status: client.ToolDone, Value: []byte(tc.value), Output: "[stderr] exit code: 9"}
		for _, open := range []bool{false, true} {
			row := (&desktop{}).toolProcessMessage(tool, open)
			if row.status != tc.want || row.failed != (tc.want != "✓ 成功") || tool.Status != client.ToolDone {
				t.Errorf("%s %s open=%v: %+v", tc.name, tc.value, open, row)
			}
		}
	}
}
func TestFriendlyProcessSummary(t *testing.T) {
	for _, tc := range []struct{ name, args, title string }{
		{"grep", `{"pattern":"func add","path":"src dir","include":"*.go"}`, "搜索内容  func add · src dir · *.go"},
		{"glob", `{"pattern":"**/*.go","path":"."}`, "查找文件  **/*.go"},
		{"grep", `{"pattern":`, "搜索内容"},
		{"read_image", `{"file_path":"logo.png"}`, "读取图片  logo.png"},
		{"str_replace_editor", `{"command":"create","path":"app.go","file_text":"body"}`, "创建文件  app.go"},
		{"other", `{"opaque":"hidden"}`, "other"},
	} {
		tool := &client.ToolCall{Name: tc.name, Args: tc.args, Status: client.ToolDone}
		for _, open := range []bool{false, true} {
			row := (&desktop{}).toolProcessMessage(tool, open)
			if row.title != tc.title || (open && row.args != tc.args) || (!open && row.args != "") {
				t.Errorf("%s open=%v: %+v", tc.name, open, row)
			}
		}
	}
}
