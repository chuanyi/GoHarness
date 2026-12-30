package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestConversationTextCopy(t *testing.T) {
	const src = "## 启动分析\n\n检查 `LoadIndex`。\n\n- 缓存\n- 扫描"
	for _, tc := range []struct {
		name         string
		kind         client.ItemKind
		target, want string
	}{
		{"assistant", client.ItemAssistant, "检查 LoadIndex。", "启动分析\n\n检查 LoadIndex。\n\n缓存\n扫描"},
		{"user", client.ItemUser, src, src},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := draftDesktop(t)
			item := &client.Item{Kind: tc.kind, Text: src}
			tt := ui.NewTester(func(c *ui.Context) { a.message(c, item, false) }, 355, 400)
			r, ok := tt.Find(tc.target)
			if !ok {
				t.Fatal(tt.Texts())
			}
			tt.ClickAt(r.X+2, r.Y+8)
			tt.Command("selectAll")
			tt.Command("copy")
			if got := tt.Clipboard(); got != tc.want {
				t.Fatalf("copied %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConversationCodeCopy(t *testing.T) {
	for _, tc := range []struct{ name, lang, code string }{
		{"short", "go", "var x = 1\n"},
		{"go", "go", "fmt.Println(\"一条超过窄窗口可见范围的长行，包含完整的末尾标记 END-CODE\")\n"},
		{"python", "python", "if ready:\n    print(\"完成\")\n"},
		{"javascript", "javascript", "console.log(42)\n"},
		{"plain", "", "\t中文注释  \n\n    保留空格\n"},
		{"unknown", "customxyz", "unknown\n"},
		{"long", "go", strings.Repeat("\t// 中文\n", 140)},
		{"wide", "bash", "echo " + strings.Repeat("very-long-", 120) + "END-CODE\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := draftDesktop(t)
			item := &client.Item{Kind: client.ItemAssistant, Text: "```" + tc.lang + "\n" + tc.code + "```"}
			tt := ui.NewTester(func(c *ui.Context) { a.message(c, item, false) }, 355, 400)
			label := tc.lang
			if label == "" {
				label = "text"
			}
			if !tt.HasText(label) {
				t.Fatalf("missing language %q", label)
			}
			if tc.name == "wide" {
				tt.Scroll(100, 50, 12000, 0)
				tt.Frame()
			}
			if err := tt.Click("Copy"); err != nil {
				t.Fatal(err)
			}
			if got := tt.Clipboard(); got != tc.code {
				t.Fatalf("copied %q, want %q", got, tc.code)
			}
			if !tt.HasText("Copied") {
				t.Fatal("no copy feedback")
			}
			tt.Advance(2100 * time.Millisecond)
			if !tt.HasText("Copy") {
				t.Fatal("copy feedback did not reset")
			}
		})
	}
}

func TestConversationStreamingCodeCopy(t *testing.T) {
	a := draftDesktop(t)
	const code = "func main() {}\n"
	item := &client.Item{Kind: client.ItemAssistant, Streaming: true, Text: "```go\n" + code}
	tt := ui.NewTester(func(c *ui.Context) { a.message(c, item, true) }, 355, 400)
	r, ok := tt.Find("Copy")
	if !ok {
		t.Fatal(tt.Texts())
	}
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	if tt.Clipboard() != "" || tt.HasText("Copied") {
		t.Fatal("copied an open code block")
	}
	item.Text += "```\n"
	tt.Frame()
	if err := tt.Click("Copy"); err != nil {
		t.Fatal(err)
	}
	if got := tt.Clipboard(); got != code {
		t.Fatalf("copied %q after closing fence", got)
	}
}

func TestUserDragAcrossSoftWrap(t *testing.T) {
	const src = "mocktool str_replace_editor " + `{"command":"create","path":"sample.txt","file_text":"MARK"}`
	for _, reverse := range []bool{false, true} {
		a := draftDesktop(t)
		item := &client.Item{Kind: client.ItemUser, Text: src, Attachments: []string{"note.txt"}}
		tt := ui.NewTester(func(c *ui.Context) { a.message(c, item, false) }, 720, 240)
		r, ok := tt.Find(src)
		if !ok || r.H < 35 {
			t.Fatalf("expected wrapped message, got %+v", r)
		}
		x, y, X, Y := r.X+1, r.Y+8, r.X+r.W-1, r.Y+r.H-8
		if reverse {
			x, y, X, Y = X, Y, x, y
		}
		tt.Press(x, y)
		tt.Move(X, Y)
		tt.Release(X, Y)
		tt.Command("copy")
		if got := tt.Clipboard(); got != src {
			t.Fatalf("reverse=%v copied %q, want %q", reverse, got, src)
		}
	}
}
