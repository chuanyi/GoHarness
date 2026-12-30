package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestContextDetailAndCompaction(t *testing.T) {
	c := client.NewConversation("a")
	c.IncludeArtifacts = true
	apply := func(seq int64, kind, data string) { c.Apply(client.Event{Seq: seq, Type: kind, Data: []byte(data)}) }
	check := func(want string) {
		t.Helper()
		if got := contextDetail(c); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	check("")
	apply(0, "request/context", `{"provider":"p","model":"m"}`)
	c.ApplyProjection("contextPressure", []byte(`{"contextWindow":128000}`))
	check("上下文 · 占用未知 / 128000 tokens")
	apply(1, "assistant/message", `{"usage":{"inputTokens":100,"cacheReadTokens":10,"cacheWriteTokens":20,"outputTokens":50}}`)
	c.ApplyProjection("contextPressure", []byte(`{"contextWindow":128000,"pressureTokens":130,"projectedTokens":150}`))
	check("上下文估算 · 150 / 128000 tokens")
	c.ModelOverride = client.ModelRef{Provider: "q", Model: "m"}
	check("")
	c.ModelOverride = client.ModelRef{}
	apply(2, "compaction/start", "{}")
	if state, _ := (&desktop{}).composerState(c, time.Now()); !c.Compacting || state != "正在压缩上下文…" {
		t.Fatal("missing progress")
	}
	apply(3, "compaction/summary", "{}")
	check("上下文 · 占用未知 / 128000 tokens")
	if len(c.Items) != 0 {
		t.Fatal("premature success")
	}
	apply(4, "compaction/end", "{}")
	if c.Compacting || len(c.Items) != 1 || c.Items[0].Text != "已压缩上下文" {
		t.Fatal(c.Items)
	}
	apply(5, "assistant/message", `{"usage":{"inputTokens":130}}`)
	c.ApplyProjection("contextPressure", []byte(`{"pressureTokens":130,"projectedTokens":144}`))
	check("上下文估算 · 144 tokens（上限未知）")
	apply(6, "assistant/message", "{}")
	check("")
	c.ApplyProjection("contextPressure", []byte(`{}`))
	if c.Context != (client.ContextPressure{}) {
		t.Fatal("omitted fields survived")
	}
}

func TestCompactionNoticeSurvivesFold(t *testing.T) {
	c := client.NewConversation("a")
	c.IncludeArtifacts = true
	c.Apply(client.Event{Seq: 1, Time: 1, Type: "turn/start", Data: []byte(`{"turn":1}`)})
	c.Apply(client.Event{Seq: 2, Type: "compaction/start"})
	c.Apply(client.Event{Seq: 3, Type: "compaction/end", Data: []byte(`{"error":"mock"}`)})
	c.Items = append(c.Items, &client.Item{Key: "e4.0", Kind: client.ItemThinking, Turn: 1}, &client.Item{Key: "e5.0", Kind: client.ItemAssistant, Turn: 1})
	c.TurnTimings[1] = client.TurnTiming{StartSeq: 1, Started: 1, Completed: true}
	rows := (&desktop{}).transcriptRows(c)
	if c.Compacting || len(rows) != 3 || rows[1].item == nil || !strings.Contains(rows[1].item.Text, "压缩失败") {
		t.Fatal(rows)
	}
}

func TestContextHintBoundaries(t *testing.T) {
	for _, tc := range []struct {
		used, window     int
		title, remaining string
	}{
		{0, 0, "占用未知", ""}, {0, 128000, "占用未知", "等待新的用量数据"}, {1500, 0, "配置窗口未知", ""},
		{1, 128000, "估算已用 <1%", "按配置约剩余 127999 tokens"},
		{48624, 128000, "估算已用 38%", "按配置约剩余 79376 tokens"},
		{999, 1000, "估算已用 >99%", "按配置约剩余 1 token"},
		{1000, 1000, "估算已用 100%", "按配置约剩余 0 tokens"},
		{1001, 1000, "估算已超出配置窗口", "约剩余 0 tokens"},
	} {
		title, amount, left := contextHint(tc.used, tc.window)
		if title != tc.title || left != tc.remaining || amount == "" {
			t.Errorf("%+v got %q %q %q", tc, title, amount, left)
		}
	}
}

func TestContextMeterHover(t *testing.T) {
	a := &desktop{}
	conv := client.NewConversation("A")
	conv.ContextRoute = client.ModelRef{Provider: "mock", Model: "m"}
	conv.ContextInput = 1500
	conv.Context = client.ContextPressure{PressureTokens: 1500, ProjectedTokens: 48624, ContextWindow: 128000}
	height := float32(100)
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Justify(ui.End).Children(func() {
			card := ui.Column(c).Width(390).Height(height).Justify(ui.End).Label("card")
			card.Children(func() { a.contextMeter(c, card, conv) })
		})
	}, 420, 480)
	tt.Frame()
	r, ok := tt.Find("上下文窗口")
	if !ok || tt.HasText("估算已用 38%") {
		t.Fatal("initial meter", r)
	}
	tt.Move(r.X+10, r.Y+12)
	for _, height = range []float32{100, 210} {
		tt.Frame()
		last, ok := tt.Find("按配置约剩余 79376 tokens")
		if !ok || last.Y+last.H >= 480-height {
			t.Fatalf("detail overlaps card or missing: %v", last)
		}
	}
	conv.ContextInput = 0
	tt.Frame()
	if !tt.HasText("占用未知") || tt.HasText("估算已用 38%") {
		t.Fatal("stale sample")
	}
	tt.Move(1, 1)
	tt.Frame()
	if tt.HasText("占用未知") {
		t.Fatal("stuck hover")
	}
}
