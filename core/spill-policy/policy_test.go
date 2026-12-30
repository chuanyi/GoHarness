package spillpolicy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	spilllocal "go-harness/core/spill-local"
	"go-harness/core/tools"
	"go-harness/llm/llm"
)

func setupPolicy(t *testing.T, cap int) (*cordis.Context, *Policy) {
	t.Helper()
	ctx := cordis.New()
	// spillStore：本地后端，root 固定到测试目录。
	store := spilllocal.NewStore(t.TempDir())
	if _, err := ctx.Provide("spillStore", store, nil); err != nil {
		t.Fatal(err)
	}
	return ctx, &Policy{ctx: ctx, cap: cap}
}

func bigResult(text string) tools.ExecutionResult {
	return tools.ExecutionResult{
		CallID:  "c1",
		Name:    "web_fetch",
		Content: []llm.ContentBlock{llm.NewTextBlock(text)},
	}
}

func TestShapeSpillsOversizedResult(t *testing.T) {
	// cap 必须容得下 notice（含长临时路径 + 取回指引），否则按 dsh 语义
	// 保留内联（另一个测试路径覆盖）。
	ctx, p := setupPolicy(t, 500)
	sess := session.FromLog(session.Header{ID: "sess_spill"}, nil)
	text := strings.Repeat("正文内容", 200) // ~2400 bytes > 500
	post := &tools.PostExecuteRequest{
		Input:    tools.ExecutionInput{CallID: "c1", Name: "web_fetch", Session: sess},
		Result:   bigResult(text),
		Decision: tools.DecisionAccept,
	}
	p.shapeResult(post.Input, post)

	got := post.Result.Content[0].Text
	if len(got) > 500 {
		t.Fatalf("replacement %d bytes > cap 500", len(got))
	}
	if !strings.Contains(got, "Omitted") || !strings.Contains(got, "Full formatted result stored at") {
		t.Fatalf("notice missing: %q", got)
	}
	// 落盘文件必须包含全文。
	root := ""
	if st, ok := cordis.GetAs[interface{ Root() string }](ctx, "spillStore"); ok {
		root = st.Root()
	}
	dir, err := os.ReadDir(root)
	if err != nil || len(dir) == 0 {
		t.Fatalf("spill root empty: %v", err)
	}
	var full string
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr == nil {
			full = string(raw)
		}
		return nil
	})
	if full != text {
		t.Fatalf("spilled file does not hold the full verbatim text (%d vs %d bytes)", len(full), len(text))
	}
}

func TestShapeKeepsSmallAndNonText(t *testing.T) {
	_, p := setupPolicy(t, 200)
	sess := session.FromLog(session.Header{ID: "sess_small"}, nil)
	post := &tools.PostExecuteRequest{
		Input:    tools.ExecutionInput{CallID: "c1", Name: "tool_x", Session: sess},
		Result:   bigResult("短结果"),
		Decision: tools.DecisionAccept,
	}
	p.shapeResult(post.Input, post)
	if post.Result.Content[0].Text != "短结果" {
		t.Fatalf("small result reshaped: %+v", post.Result.Content)
	}
	// 非纯文本：跳过。
	post.Result = tools.ExecutionResult{CallID: "c2", Name: "tool_x", Content: []llm.ContentBlock{
		{Type: llm.BlockText, Text: strings.Repeat("x", 500)},
		{Type: llm.BlockImage},
	}}
	p.shapeResult(post.Input, post)
	if len(post.Result.Content) != 2 {
		t.Fatal("non-text result must pass through untouched")
	}
	// 错误结果：跳过。
	post.Result = tools.ExecutionResult{CallID: "c3", Name: "tool_x", IsError: true, Content: []llm.ContentBlock{llm.NewTextBlock(strings.Repeat("x", 500))}}
	p.shapeResult(post.Input, post)
	if post.Result.Content[0].Text != strings.Repeat("x", 500) {
		t.Fatal("error result must pass through untouched")
	}
	// read：跳过（避免 read → spill → read 循环）。
	post.Result = bigResult(strings.Repeat("x", 500))
	post.Input.Name = "read"
	p.shapeResult(post.Input, post)
	if len(post.Result.Content[0].Text) != 500 {
		t.Fatal("read must pass through untouched")
	}
}

func TestShapeDegradesWithoutSession(t *testing.T) {
	_, p := setupPolicy(t, 100)
	text := strings.Repeat("x", 500)
	post := &tools.PostExecuteRequest{
		Input:    tools.ExecutionInput{CallID: "c1", Name: "tool_x"},
		Result:   bigResult(text),
		Decision: tools.DecisionAccept,
	}
	p.shapeResult(post.Input, post)
	if post.Result.Content[0].Text != text {
		t.Fatal("no-session call must keep the inline result")
	}
}

func TestShapeDegradesWithoutBackend(t *testing.T) {
	ctx := cordis.New()
	p := &Policy{ctx: ctx, cap: 100}
	sess := session.FromLog(session.Header{ID: "sess_nobackend"}, nil)
	text := strings.Repeat("x", 500)
	post := &tools.PostExecuteRequest{
		Input:    tools.ExecutionInput{CallID: "c1", Name: "tool_x", Session: sess},
		Result:   bigResult(text),
		Decision: tools.DecisionAccept,
	}
	p.shapeResult(post.Input, post)
	if post.Result.Content[0].Text != text {
		t.Fatal("no-backend call must keep the inline result")
	}
}

func TestPreviewRuneBoundary(t *testing.T) {
	// 多字节 rune 不得在预览边界被腰斩。
	text := strings.Repeat("中", 300)
	kept, omitted := preview(text, 100)
	if omitted <= 0 {
		t.Fatalf("omitted = %d", omitted)
	}
	if len(kept) > 100 || strings.ContainsRune(kept, '�') {
		t.Fatalf("preview corrupt: %d bytes", len(kept))
	}
	if kept != "" && !strings.HasPrefix(text, kept[:6]) {
		t.Fatalf("preview head mismatch")
	}
	_ = kept
}
