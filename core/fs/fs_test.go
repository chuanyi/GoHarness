package fs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/tools"
	"go-harness/util/losslessjson"
)

func TestLocalReadWriteList(t *testing.T) {
	root := t.TempDir()
	l := NewLocal(root)
	ctx := context.Background()

	if err := l.Write(ctx, "docs/a.txt", []byte("hello"), FsWriteIntent{Kind: IntentCreateIfAbsent}); err != nil {
		t.Fatal(err)
	}
	data, err := l.Read(ctx, "docs/a.txt")
	if err != nil || string(data) != "hello" {
		t.Fatalf("read: %q err=%v", data, err)
	}
	entries, err := l.List(ctx, "docs")
	if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
		t.Fatalf("list: %+v err=%v", entries, err)
	}
	if !l.Exists("docs/a.txt") || l.Exists("docs/missing.txt") {
		t.Fatal("Exists wrong")
	}
	// 磁盘核验。
	if _, err := os.Stat(filepath.Join(root, "docs", "a.txt")); err != nil {
		t.Fatalf("file not on disk: %v", err)
	}
}

func TestLocalContainment(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	l := NewLocal(root)
	ctx := context.Background()

	// 相对路径穿越。
	if _, err := l.Read(ctx, "../secret.txt"); err == nil || !strings.Contains(err.Error(), "outside workspace") {
		t.Fatalf("relative escape allowed: %v", err)
	}
	// 绝对路径指向工作区外。
	escape := filepath.Join(outside, "secret.txt")
	if err := l.Write(ctx, escape, []byte("x"), FsWriteIntent{}); err == nil || !strings.Contains(err.Error(), "outside workspace") {
		t.Fatalf("absolute escape allowed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); !os.IsNotExist(err) {
		t.Fatal("escape wrote outside the workspace")
	}
}

func newTestRuntime(t *testing.T, root string) (*cordis.Context, *tools.ToolRuntime, *Local) {
	t.Helper()
	ctx := cordis.New()
	rt := tools.NewRuntime(ctx)
	if _, err := ctx.Provide("tools", rt, nil); err != nil {
		t.Fatal(err)
	}
	l := NewLocal(root)
	if err := RegisterFileTools(ctx, l, nil); err != nil {
		t.Fatal(err)
	}
	return ctx, rt, l
}

func exec(t *testing.T, rt *tools.ToolRuntime, name, argsJSON string) tools.ExecutionResult {
	t.Helper()
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      name,
		Arguments: losslessjson.MustUnmarshal([]byte(argsJSON)),
		AgentID:   "agent_1",
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestFileToolsRoundTrip(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)

	write := exec(t, rt, "write", `{"file_path":"n.txt","content":"第一行\n第二行"}`)
	if write.IsError {
		t.Fatalf("write: %+v", write)
	}
	read := exec(t, rt, "read", `{"file_path":"n.txt"}`)
	if read.IsError || !strings.Contains(read.Content[0].Text, "第二行") {
		t.Fatalf("read: %+v", read)
	}
	edit := exec(t, rt, "edit", `{"file_path":"n.txt","old_string":"第一行","new_string":"替换行"}`)
	if edit.IsError {
		t.Fatalf("edit: %+v", edit)
	}
	read = exec(t, rt, "read", `{"file_path":"n.txt"}`)
	if !strings.Contains(read.Content[0].Text, "替换行") || strings.Contains(read.Content[0].Text, "第一行") {
		t.Fatalf("edit not applied: %+v", read.Content[0].Text)
	}
	list := exec(t, rt, "list_dir", `{"path":"."}`)
	if !strings.Contains(list.Content[0].Text, "n.txt") {
		t.Fatalf("list: %+v", list.Content[0].Text)
	}
}

func TestEditUniqueness(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)
	exec(t, rt, "write", `{"file_path":"dup.txt","content":"a b a"}`)

	notFound := exec(t, rt, "edit", `{"file_path":"dup.txt","old_string":"zzz","new_string":"x"}`)
	if !notFound.IsError || !strings.Contains(notFound.Error, "old_string was not found") {
		t.Fatalf("not-found edit: %+v", notFound)
	}
	multi := exec(t, rt, "edit", `{"file_path":"dup.txt","old_string":"a","new_string":"x"}`)
	if !multi.IsError || !strings.Contains(multi.Error, "matched 2 times") {
		t.Fatalf("multi-occurrence edit: %+v", multi)
	}
}

func TestFileToolsEvents(t *testing.T) {
	root := t.TempDir()
	ctx, rt, _ := newTestRuntime(t, root)

	var observed, wrote, edited int
	if _, err := cordis.On(ctx, Observed, func(ObservedPayload) { observed++ }); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWaterfall(ctx, WriteIntent, func(payload IntentPayload, next func() (*FsWriteIntent, error)) (*FsWriteIntent, error) {
		wrote++
		return next()
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cordis.OnWaterfall(ctx, EditIntent, func(payload IntentPayload, next func() (*FsVersion, error)) (*FsVersion, error) {
		edited++
		return next()
	}); err != nil {
		t.Fatal(err)
	}

	exec(t, rt, "write", `{"file_path":"e.txt","content":"x"}`)
	exec(t, rt, "read", `{"file_path":"e.txt"}`)
	exec(t, rt, "edit", `{"file_path":"e.txt","old_string":"x","new_string":"y"}`)

	if observed != 3 || wrote != 1 || edited != 1 {
		t.Fatalf("events: observed=%d wrote=%d edited=%d, want 3/1/1", observed, wrote, edited)
	}
}

func TestFileToolsSessionCwd(t *testing.T) {
	root := t.TempDir()
	ws := t.TempDir()
	// 会话工作区里放一个标志文件。
	if err := os.WriteFile(filepath.Join(ws, "ws-marker.txt"), []byte("ws"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rt, _ := newTestRuntime(t, root)

	// 会话 cwd 指向工作区：list_dir "." 必须列出工作区内容而非插件 root。
	sess := session.FromLog(session.Header{Version: 0, ID: "s1", CreatedAt: 1, Cwd: ws}, nil)
	res, err := rt.Execute(tools.ExecutionInput{
		CallID:    "c1",
		Name:      "list_dir",
		Arguments: losslessjson.MustUnmarshal([]byte(`{"path":"."}`)),
		AgentID:   "agent_1",
		Session:   sess,
		Signal:    context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || !strings.Contains(res.Content[0].Text, "ws-marker.txt") {
		t.Fatalf("session cwd ignored: %+v", res)
	}

	// 非会话调用回落到插件 root，不得泄露会话工作区。
	plain := exec(t, rt, "list_dir", `{"path":"."}`)
	if strings.Contains(plain.Content[0].Text, "ws-marker.txt") {
		t.Fatalf("non-session call leaked session workspace: %+v", plain.Content[0].Text)
	}
}

func TestWriteRequiresApproval(t *testing.T) {
	root := t.TempDir()
	_, rt, _ := newTestRuntime(t, root)
	rt.SetApprovalHook(func(input tools.ExecutionInput, def *tools.ToolDefinition) (bool, string, error) {
		return false, "denied", nil
	})
	res := exec(t, rt, "write", `{"file_path":"x.txt","content":"x"}`)
	if !res.IsError || !strings.Contains(res.Error, "denied") {
		t.Fatalf("write must be gated: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "x.txt")); !os.IsNotExist(err) {
		t.Fatal("file written despite denial")
	}
}
