package main

import (
	"testing"
	"time"

	"go-harness/tui/client"
)

func TestExecutionStatusAndClock(t *testing.T) {
	c := client.NewConversation("a")
	a := &desktop{focusID: "a", store: &client.Store{Conv: c}, sending: map[string]bool{}, stopping: map[string]bool{}}
	check := func(ms int64, want string, next time.Duration) {
		t.Helper()
		got, delay := a.composerState(c, time.UnixMilli(1000+ms))
		if got != want || delay != next {
			t.Fatalf("at %d got %q %s want %q %s", ms, got, delay, want, next)
		}
	}
	check(0, "", 0)
	a.sending["a"] = true
	check(0, "正在提交…", 0)
	delete(a.sending, "a")
	for i, kind := range []string{"turn/start", "step/start", "request/header"} {
		c.Apply(client.Event{Seq: int64(i + 1), Time: 1000, Type: kind, Data: []byte(`{"turn":1,"step":1}`)})
	}
	check(2999, "等待回复", time.Millisecond)
	check(3000, "等待回复 · 3 秒", time.Second)
	check(4550, "等待回复 · 4 秒", 450*time.Millisecond)
	c.Apply(client.Event{Seq: 4, Type: "assistant/chunk", Data: []byte(`{"turn":1,"step":1,"chunk":{"type":"text-delta","text":"ok"}}`)})
	check(5000, "生成回复中 · 5 秒", time.Second)
	c.Apply(client.Event{Seq: 5, Type: "step/end", Data: []byte(`{"turn":1,"step":1}`)})
	check(6000, "处理中 · 6 秒", time.Second)
	ask := &client.Ask{AgentID: "b", Kind: client.AskApproval}
	a.store.Asks = []*client.Ask{ask}
	check(6000, "处理中 · 6 秒", time.Second)
	ask.AgentID = "a"
	check(6000, "等待你审批", 0)
	ask.Kind = client.AskQuestion
	check(6000, "等待你回答", 0)
	a.stopping["a"] = true
	check(6000, "正在停止…", 0)
	delete(a.stopping, "a")
	a.store.Asks = nil
	c.TurnStarted = 0
	check(6000, "处理中", 0)
	c.Apply(client.Event{Seq: 6, Type: "turn/end", Data: []byte(`{"turn":1,"reason":{"kind":"completed"}}`)})
	check(6000, "", 0)
}

func TestExecutionToolLabels(t *testing.T) {
	for _, tc := range []struct{ name, args, want string }{
		{"bash", "", "处理命令"}, {"read_file", "", "读取文件"}, {"write", "", "写入文件"}, {"apply_patch", "", "编辑文件"},
		{"str_replace_editor", `{"command":"view"}`, "读取文件"}, {"str_replace_editor", `{"command":"create"}`, "编辑文件"},
		{"str_replace_editor", "{", "处理工具调用"}, {"unknown", "", "处理工具调用"},
	} {
		if got := executionLabel(client.RunningTool, &client.ToolCall{Name: tc.name, Args: tc.args}); got != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}
