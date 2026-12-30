package sessiontitle

import (
	"encoding/json"
	"strings"
	"testing"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// event builds one log entry whose data is the lossless encoding of v.
func event(t *testing.T, seq int64, evType string, v any) session.Event {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	data, err := losslessjson.Unmarshal(raw)
	if err != nil {
		t.Fatalf("lossless %T: %v", v, err)
	}
	return session.Event{Seq: seq, Time: seq * 1000, Type: evType, Data: data}
}

func titleEvent(t *testing.T, seq int64, title string, source Source) session.Event {
	t.Helper()
	return event(t, seq, EventType, EventData(title, []int64{1}, source))
}

func TestFoldTitleLastWins(t *testing.T) {
	events := []session.Event{
		event(t, 1, "user/message", llm.NewUserMessage("hello")),
		titleEvent(t, 2, "第一个标题", Source{Kind: SourceFallback}),
		event(t, 3, "turn/start", map[string]any{}),
		titleEvent(t, 4, "第二个标题", Source{Kind: SourceProvider, Provider: "p", Model: &ModelRoute{Provider: "deepseek", Model: "v4"}}),
	}
	snap, ok := FoldTitle(events)
	if !ok {
		t.Fatal("FoldTitle: want a title")
	}
	if snap.Title != "第二个标题" {
		t.Fatalf("title = %q, want the last one", snap.Title)
	}
	if snap.EventSeq != 4 || snap.UpdatedAt != 4000 {
		t.Fatalf("provenance = seq %d time %d, want 4/4000", snap.EventSeq, snap.UpdatedAt)
	}
	if snap.Source.Kind != SourceProvider || snap.Source.Model == nil || snap.Source.Model.Model != "v4" {
		t.Fatalf("source = %+v, want the provider route", snap.Source)
	}
	if snap.Pinned() {
		t.Fatal("a provider title must not pin")
	}
}

func TestFoldTitleEmptyLog(t *testing.T) {
	if _, ok := FoldTitle(nil); ok {
		t.Fatal("empty log must fold to no title")
	}
	events := []session.Event{event(t, 1, "user/message", llm.NewUserMessage("hi"))}
	if _, ok := FoldTitle(events); ok {
		t.Fatal("a log with no session/title must fold to no title")
	}
}

// A user rename pins: this is the fact the worker re-checks before every
// automatic append, and the only reason a resumed session stops regenerating.
func TestFoldTitleUserPin(t *testing.T) {
	events := []session.Event{
		titleEvent(t, 1, "auto", Source{Kind: SourceFallback}),
		titleEvent(t, 2, "手改的名字", Source{Kind: SourceUser}),
	}
	snap, ok := FoldTitle(events)
	if !ok || !snap.Pinned() {
		t.Fatalf("snapshot = %+v, want a pinned user title", snap)
	}
}

func TestTitleOf(t *testing.T) {
	if got := TitleOf(titleEvent(t, 1, "标题", Source{Kind: SourceFallback})); got != "标题" {
		t.Fatalf("TitleOf = %q", got)
	}
	if got := TitleOf(event(t, 1, "turn/start", map[string]any{})); got != "" {
		t.Fatalf("TitleOf(non-title event) = %q, want empty", got)
	}
}

// The Source.Kind filter is what keeps synthetic `user/message` events out of
// title derivation. The compaction checkpoint is the dangerous one: it is a
// real user-role message in the log, and titling a session after its own
// compaction summary would be nonsense.
func TestCollectMessagesSkipsNonHuman(t *testing.T) {
	checkpoint := llm.NewUserMessage("## Primary Request and Intent")
	checkpoint.Source = llm.Source{Kind: llm.SourcePlugin, Plugin: "compact"}
	toolResult := llm.NewUserMessage("tool output")
	toolResult.Source = llm.Source{Kind: llm.SourceTool, CallID: "c1"}
	blank := llm.NewUserMessage("   \t \n ")

	events := []session.Event{
		event(t, 1, "user/message", checkpoint),
		event(t, 2, "user/message", blank),
		event(t, 3, "user/message", llm.NewUserMessage("修复会话标题")),
		event(t, 4, "user/message", toolResult),
		event(t, 5, "user/message", llm.NewUserMessage("再来一句")),
	}
	got := CollectMessages(events, 0)
	if len(got) != 2 {
		t.Fatalf("CollectMessages = %+v, want only the two human messages", got)
	}
	if got[0].Seq != 3 || got[0].Text != "修复会话标题" {
		t.Fatalf("first eligible = %+v", got[0])
	}
	if got[1].Seq != 5 {
		t.Fatalf("second eligible = %+v", got[1])
	}
}

func TestCollectMessagesThroughSeq(t *testing.T) {
	events := []session.Event{
		event(t, 1, "user/message", llm.NewUserMessage("one")),
		event(t, 2, "user/message", llm.NewUserMessage("two")),
	}
	if got := CollectMessages(events, 1); len(got) != 1 || got[0].Seq != 1 {
		t.Fatalf("CollectMessages(throughSeq=1) = %+v", got)
	}
}

func TestNormalizeTitle(t *testing.T) {
	cases := []struct{ in, want string }{
		{"  普通标题  ", "普通标题"},
		{"多\t行\n空白", "多 行 空白"},
		{"\x1b[31m红色\x1b[0m标题", "红色标题"},
		{"\x1b]0;window title\x07正文", "正文"},
		{"控制\x00\x01\x02字符", "控制字符"},
		{"\x7f删除", "删除"},
		{"\u202e反转零宽", "反转零宽"},
	}
	for _, c := range cases {
		if got := NormalizeTitle(c.in, MaxTitleBytes); got != c.want {
			t.Fatalf("NormalizeTitle(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Regression: the truncator must keep the LEADING bytes. The pre-move
// implementation advanced its input inside the loop and then re-sliced the
// remainder, so it returned a window from the MIDDLE of the string — invisible
// against strings.Repeat("中", n), fatal for a real Chinese first prompt.
func TestTruncateUTF8KeepsLeadingBytes(t *testing.T) {
	if got := TruncateUTF8("abcdef", 3); got != "abc" {
		t.Fatalf("TruncateUTF8(ascii) = %q, want %q", got, "abc")
	}
	if got := TruncateUTF8("修复会话标题显示问题", 12); got != "修复会话" {
		t.Fatalf("TruncateUTF8(cjk) = %q, want %q", got, "修复会话")
	}
	// 预算不足一个码点时宁可返回空，也不腰斩。
	if got := TruncateUTF8("中文", 2); got != "" {
		t.Fatalf("TruncateUTF8(under one rune) = %q, want empty", got)
	}
	long := strings.Repeat("中", 100)
	got := NormalizeTitle(long, 80)
	if len(got) > 80 || !strings.HasPrefix(long, got) {
		t.Fatalf("truncation corrupt: %d bytes, %q", len(got), got)
	}
}

func TestFallbackTitle(t *testing.T) {
	cases := []struct {
		name              string
		in                string
		maxWords, maxByte int
		want              string
	}{
		{"leading words", "add a logout button to the profile page", 5, 40, "add a logout button to"},
		{"fewer words than cap", "hello world", 5, 40, "hello world"},
		{"whitespace collapses", "  fix\tthe   build \n now  ", 5, 40, "fix the build now"},
		// 中文无空格：整句算一个词，等价于按字节取前缀。
		{"cjk is one word", "修复会话标题显示成工作区名字的问题", 5, 12, "修复会话"},
		{"control chars stripped", "\x1b[31m红色\x1b[0m标题", 5, 40, "红色标题"},
		{"empty after cleaning", "\x00\x01", 5, 40, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := FallbackTitle(c.in, c.maxWords, c.maxByte); got != c.want {
				t.Fatalf("FallbackTitle(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestEventDataRoundTrip(t *testing.T) {
	ev := event(t, 7, EventType, EventData("标题", nil, Source{Kind: SourceUser}))
	snap, ok := FoldTitle([]session.Event{ev})
	if !ok || snap.Title != "标题" || !snap.Pinned() {
		t.Fatalf("round trip = %+v, ok=%v", snap, ok)
	}
	// messageSeqs 必须是数组而非 null（客户端按数组读）。
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"messageSeqs":[]`) {
		t.Fatalf("messageSeqs must serialize as an array: %s", raw)
	}
}
