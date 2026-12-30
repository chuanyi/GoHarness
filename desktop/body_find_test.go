package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestBodyFindMessagesAndNavigation(t *testing.T) {
	row := func(k string, kind client.ItemKind, s string) transcriptRow {
		return transcriptRow{item: &client.Item{Key: k, Kind: kind, Text: s}}
	}
	rows := []transcriptRow{row("e1.0", client.ItemUser, "中文 K+ k+"), row("e2.0", client.ItemTool, "k+"), row("e3.0", client.ItemAssistant, "中文 K+"), row("e4.0", client.ItemThinking, "k+")}
	f := &bodyFind{query: "k+"}
	refresh := func(rev uint64) { f.update(rows, rev, 0); f.navigate(rows) }
	refresh(1)
	if len(f.hits) != 2 || f.active != "e1.0" || len(f.cache["e1.0"].ranges[[2]int{0, -1}]) != 2 {
		t.Fatal(f.hits)
	}
	if rs := f.cache["e1.0"].ranges[[2]int{0, -1}]; rs[0] != [2]int{3, 5} || rs[1] != [2]int{6, 8} {
		t.Fatal(rs)
	}
	f.step = -1
	refresh(1)
	if f.active != "e3.0" {
		t.Fatal("backward wrap")
	}
	rows = append([]transcriptRow{row("e0.0", client.ItemUser, "k+")}, rows...)
	refresh(1)
	if len(f.hits) != 3 || f.current != 2 || f.active != "e3.0" {
		t.Fatal("page stole current match")
	}
	f.step = 1
	refresh(1)
	if f.active != "e0.0" {
		t.Fatal("forward wrap")
	}
	f.query = "中文"
	refresh(1)
	if len(f.hits) != 2 {
		t.Fatal("Chinese")
	}
	f.query = "miss"
	refresh(1)
	if len(f.hits) != 0 || f.active != "" {
		t.Fatal("stale hit")
	}
	rows[3].item.Text += "miss"
	refresh(2)
	if f.active != "e3.0" {
		t.Fatal("stream did not refresh")
	}
	f.query = ""
	refresh(2)
	if f.cache != nil || f.active != "" {
		t.Fatal("clear")
	}
}

func TestBodyFindIsolatedReader(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	a.focusID, a.lastID = "A", "A"
	conv := client.NewConversation("A")
	conv.Header.ID = "A"
	a.store.Conv = conv
	for i := 0; i < 80; i++ {
		key := fmt.Sprintf("e%d.0", i)
		conv.Items = append(conv.Items, &client.Item{Kind: client.ItemUser, Key: key, Text: "message " + key})
	}
	a.input = "draft"
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.transcript(c, conv, 800) })
	}, 800, 420)
	tt.Frame()
	for _, bottom := range []bool{true, false} {
		if !bottom {
			tt.Scroll(300, 160, 0, -622)
			tt.Frame()
		}
		a.captureThread()
		before := a.views["A"]
		if (before.Anchor == "") != bottom {
			t.Fatal(before)
		}
		a.openSearch()
		a.openBodyFind()
		if a.searchOpen || a.find == nil {
			t.Fatal("search collision")
		}
		a.find.query = "message e7."
		tt.Frame()
		if a.find.active != "e7.0" {
			t.Fatal(a.find.active)
		}
		a.captureThread()
		if got := a.views["A"]; got != before {
			t.Fatalf("transient view persisted %+v", got)
		}
		a.closeBodyFind(true)
		tt.Frame()
		a.captureThread()
		if got := a.views["A"]; got != before || a.thread.AtEnd() != bottom {
			t.Fatalf("lost position %+v -> %+v", before, got)
		}
	}
	a.openBodyFind()
	a.openSearch()
	if a.find != nil {
		t.Fatal("side search did not cancel")
	}
	a.shellInputFocused = true
	a.openBodyFind()
	if a.find != nil {
		t.Fatal("terminal focus")
	}
	a.shellInputFocused = false
	a.about = true
	a.openBodyFind()
	if a.find != nil {
		t.Fatal("modal")
	}
	a.about = false
	a.openBodyFind()
	a.resetTranscript()
	if a.find != nil {
		t.Fatal("switch retained results")
	}
}

func TestBodyFindCopyPreservesText(t *testing.T) {
	for _, kind := range []client.ItemKind{client.ItemUser, client.ItemAssistant} {
		a := draftDesktop(t)
		src := "mocktool str_replace_editor 给文件 sample.txt 加一条标记 MARK " + strings.Repeat("abc ", 15) + "end"
		if kind == client.ItemAssistant {
			src = "~~~go\nprintln(42) // MARK\n~~~"
		}
		item := &client.Item{Kind: kind, Key: "e1.0", Text: src}
		a.find = &bodyFind{query: "MARK"}
		a.find.update([]transcriptRow{{item: item}}, 1, 0)
		tt := ui.NewTester(func(c *ui.Context) { a.message(c, item, false) }, 720, 240)
		if kind == client.ItemAssistant {
			if err := tt.Click("Copy"); err != nil {
				t.Fatal(err)
			}
			if got := tt.Clipboard(); got != "println(42) // MARK\n" {
				t.Fatal(got)
			}
		} else {
			r, ok := tt.Find(src)
			if !ok {
				t.Fatal(tt.Texts())
			}
			tt.Press(r.X+1, r.Y+8)
			tt.Move(r.X+r.W-1, r.Y+r.H-8)
			tt.Release(r.X+r.W-1, r.Y+r.H-8)
			tt.Command("copy")
			if got := tt.Clipboard(); got != src {
				t.Fatalf("copy %q", got)
			}
		}
	}
}

func TestBodyFindPageOwnershipAndProgress(t *testing.T) {
	f := &bodyFind{indexed: "new"}
	page := historyPage{HasMore: true, Records: []client.FollowRecord{{Event: client.Event{Seq: 50}}}}
	if f.acceptPage(nil, 100, page, nil) || f.acceptPage(&bodyFind{}, 100, page, nil) {
		t.Fatal("stale page")
	}
	if f.acceptPage(f, 50, page, nil) || !f.failed {
		t.Fatal("stationary cursor")
	}
	if f.acceptPage(f, 100, historyPage{HasMore: true}, nil) || !f.failed {
		t.Fatal("empty continuation")
	}
	if f.acceptPage(f, 100, page, fmt.Errorf("read failed")) || !f.failed {
		t.Fatal("error")
	}
	if !f.acceptPage(f, 100, page, nil) || f.failed {
		t.Fatal("valid retry")
	}
	f.indexed = ""
	if f.acceptPage(f, 100, page, nil) {
		t.Fatal("cleared")
	}
}

func TestBodyFindIME(t *testing.T) {
	a := draftDesktop(t)
	conv := client.NewConversation("A")
	conv.Header.ID = "A"
	a.focusID, a.lastID = "A", "A"
	a.store.Conv = conv
	for i := range 2 {
		conv.Items = append(conv.Items, &client.Item{Kind: client.ItemUser, Key: fmt.Sprintf("e%d.0", i), Text: "中文"})
	}
	a.openBodyFind()
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.transcript(c, conv, 800) }) }, 800, 400)
	tt.Frame()
	tt.Compose("zhong", 5)
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.find == nil || a.find.active != "" || a.find.indexed != "" {
		t.Fatal("preedit consumed")
	}
	tt.Type("中文")
	tt.Frame()
	if len(a.find.hits) != 2 || a.find.current != 0 {
		t.Fatalf("commit %q: %v", a.find.query, a.find.hits)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.find.current != 1 {
		t.Fatal("next")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.find != nil {
		t.Fatal("escape")
	}
}

func TestBodyFindVisibleMarkdown(t *testing.T) {
	const source = "项目**进度** *Fast* `API` [说明](#hidden-url-99) &amp; 计划\n\n- **列表**内容\n\n| 环境 | 结果 |\n|---|---|\n| 开发 | **通过** |\n\n~~~go\nprintln(123)\n~~~"
	item := &client.Item{Kind: client.ItemAssistant, Text: source, Key: "e31.0"}
	rows := []transcriptRow{{item: item}}
	f := &bodyFind{}
	for _, s := range []string{"项目进度 Fast API 说明 & 计划", "进度 fast api", "列表内容", "通过", "println(123)", "说明"} {
		f.query = s
		f.update(rows, 1, 0)
		f.navigate(rows)
		if len(f.hits) != 1 || f.active != item.Key {
			t.Fatalf("no hit for %q", s)
		}
	}
	for _, s := range []string{"**", "~~~", "hidden-url", "&amp;", "|---", "go"} {
		f.query = s
		f.update(rows, 1, 0)
		f.navigate(rows)
		if len(f.hits) != 0 {
			t.Fatalf("matched hidden syntax %q", s)
		}
	}
	if item.Text != source {
		t.Fatal("rewrote Markdown")
	}
	item.Text = "更新**计划**"
	item.Streaming = true
	f.query = "更新计划"
	f.update(rows, 2, 0)
	if len(f.hits) != 1 {
		t.Fatal("streaming")
	}
	item.Text = "更新[计划](#private)"
	item.Streaming = false
	f.update(rows, 3, 0)
	if len(f.hits) != 1 {
		t.Fatal("commit")
	}
}

func TestBodyFindDenseRanges(t *testing.T) {
	got := bodyRanges(strings.Repeat("字", 100000), "字")
	if len(got) != 1 || got[0] != [2]int{0, 100000} {
		t.Fatal("adjacent hits not merged")
	}
	if foldBodyText("kKsS") != foldBodyText("Kkſs") {
		t.Fatal("simple fold cycles")
	}
}

func BenchmarkBodyFindRich(b *testing.B) {
	rows := make([]transcriptRow, 220)
	for i := range rows {
		rows[i].item = &client.Item{Kind: client.ItemAssistant, Key: fmt.Sprintf("e%d.0", i), Text: strings.Repeat("检查 **订单** `API` 和 [支付](#hidden)；", 10)}
	}
	for _, mode := range []string{"cold", "change", "idle"} {
		b.Run(mode, func(b *testing.B) {
			f := bodyFind{query: "订单 API"}
			f.update(rows, 1, 0)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				switch mode {
				case "cold":
					f = bodyFind{query: "订单 API"}
				case "change":
					f.query = []string{"支付", "订单 API"}[i%2]
				}
				f.update(rows, 1, 0)
			}
		})
	}
}

func TestBodyFindRevealsFirstHeadingAfterLayout(t *testing.T) {
	a := draftDesktop(t)
	a.statePath = ""
	a.focusID, a.lastID = "A", "A"
	conv := client.NewConversation("A")
	conv.Header.ID = "A"
	a.store.Conv = conv
	conv.Items = []*client.Item{
		{Kind: client.ItemAssistant, Key: "e1.0", Text: strings.Repeat("paragraph\n\n", 80) + "## First **target**\n\n" + strings.Repeat("more\n\n", 40) + "## Second target"},
		{Kind: client.ItemUser, Key: "e2.0", Text: "latest"},
	}
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.transcript(c, conv, 800) }) }, 800, 420)
	tt.Frame()
	a.openBodyFind()
	a.find.query = "target"
	for range 4 {
		tt.Frame()
	}
	first, ok := tt.Find("First target")
	if !ok || first.Y < 40 || first.Y+first.H > 420 || len(a.find.hits) != 1 {
		t.Fatalf("first %+v hits %v", first, a.find.hits)
	}
	tt.Scroll(300, 160, 0, -140)
	tt.Frame()
	moved, _ := tt.Find("First target")
	if moved.Y == first.Y {
		t.Fatal("search kept recentering")
	}
	a.closeBodyFind(true)
	tt.Frame()
	if !a.thread.AtEnd() {
		t.Fatal("lost bottom follow")
	}
}
