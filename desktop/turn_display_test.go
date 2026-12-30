package main

import (
	"encoding/json"
	"slices"
	"testing"

	"go-harness/tui/client"
	"go-harness/util/wire"
)

func TestTranscriptFoldsOnlyFinishedTurnProcesses(t *testing.T) {
	a := newDesktop("", "")
	conv := client.NewConversation("session")
	conv.IncludeArtifacts = true
	apply := func(seq, milliseconds int64, typ, data string) {
		conv.Apply(client.Event{Seq: seq, Time: milliseconds, Type: typ, Data: json.RawMessage(data)})
	}
	keys := func() []string {
		var result []string
		for _, row := range a.transcriptRows(conv) {
			result = append(result, row.key())
		}
		return result
	}
	check := func(want ...string) {
		t.Helper()
		if got := keys(); !slices.Equal(got, want) {
			t.Fatalf("transcript rows: got %v, want %v", got, want)
		}
	}
	apply(1, 1_000, "turn/start", `{"turn":1}`)
	apply(2, 1_010, "user/message", `{"role":"user","content":[{"type":"text","text":"整理文件"}]}`)
	apply(3, 1_100, "assistant/message", `{"turn":1,"step":1,"message":{"content":[{"type":"text","text":"检查目录"}]}}`)
	apply(4, 1_200, "tool/call", `{"turn":1,"step":1,"callId":"a","name":"read"}`)
	apply(5, 1_300, "user/message", `{"role":"user","content":[{"type":"text","text":"只整理 Markdown"}]}`)
	apply(6, 1_400, "assistant/message", `{"turn":1,"step":2,"message":{"content":[{"type":"text","text":"完成"},{"type":"reasoning","text":"确认输出"},{"type":"text","text":"文件已整理"}]}}`)
	apply(7, 1_450, "workspace/changes", `{"turn":1,"total":1}`)
	check("e2.0", "e3.0", "e4.0", "e5.0", "e6.0", "e6.1", "e6.2", "e7.0")
	apply(8, 64_000, "turn/end", `{"turn":1,"reason":{"kind":"completed"}}`)
	check("e2.0", "turn:e6.2", "e5.0", "e6.0", "e6.2", "e7.0")
	group := a.transcriptRows(conv)[1].group
	if group.timing.Ended-group.timing.Started != 63_000 || group.anchor != "e3.0" {
		t.Fatalf("unexpected group: %+v", group)
	}
	a.expandedTurns[group.key] = true
	a.threadDisplay = transcriptDisplay{}
	check("e2.0", "turn:e6.2", "e3.0", "e4.0", "e5.0", "e6.1", "e6.0", "e6.2", "e7.0")
	apply(9, 65_000, "turn/start", `{"turn":2}`)
	apply(10, 65_100, "tool/call", `{"turn":2,"step":1,"callId":"b","name":"read"}`)
	apply(11, 65_200, "assistant/message", `{"turn":2,"step":2,"message":{"content":[{"type":"text","text":"进行中"}]}}`)
	apply(12, 65_300, "turn/end", `{"turn":2,"reason":{"kind":"`+wire.Canceled+`"}}`)
	check("e2.0", "turn:e6.2", "e3.0", "e4.0", "e5.0", "e6.1", "e6.0", "e6.2", "e7.0", "e10.0", "e11.0", "e12.0")
}

func TestTranscriptTurnTimingAcrossHistoryPages(t *testing.T) {
	a := newDesktop("", "")
	conv := client.NewConversation("session")
	conv.IncludeArtifacts = true
	conv.Apply(client.Event{Seq: 20, Time: 90_000, Type: "assistant/message", Data: json.RawMessage(`{"turn":3,"step":2,"message":{"content":[{"type":"text","text":"完成"}]}}`)})
	conv.Apply(client.Event{Seq: 21, Time: 95_000, Type: "turn/end", Data: json.RawMessage(`{"turn":3,"reason":{"kind":"completed"}}`)})
	a.history = []*client.Item{
		{Key: "e13.0", Kind: client.ItemCommand, Text: "/status"},
		{Key: "e17.0", Kind: client.ItemTool, Turn: 3},
	}
	a.historyTiming = map[int]client.TurnTiming{3: {Started: 20_000, StartSeq: 15}}
	rows := a.transcriptRows(conv)
	if len(rows) != 3 || rows[0].key() != "e13.0" || rows[2].key() != "e20.0" {
		t.Fatalf("unexpected rows after paging: %+v", rows)
	}
	if group := rows[1].group; group == nil || group.timing.Ended-group.timing.Started != 75_000 || group.anchor != "e17.0" {
		t.Fatalf("unexpected group after paging: %+v", group)
	}
}

func TestCompletedTurnPlacesResultsAfterReply(t *testing.T) {
	a := newDesktop("", "")
	conv := client.NewConversation("session")
	conv.IncludeArtifacts = true
	for _, ev := range []client.Event{
		{Seq: 1, Time: 1_000, Type: "turn/start", Data: json.RawMessage(`{"turn":1}`)},
		{Seq: 2, Time: 1_010, Type: "user/message", Data: json.RawMessage(`{"role":"user","content":[{"type":"text","text":"整理文件"}]}`)},
		{Seq: 3, Time: 1_020, Type: "workspace/changes", Data: json.RawMessage(`{"turn":1,"total":1}`)},
		{Seq: 4, Time: 1_030, Type: "deliverables/presented", Data: json.RawMessage(`{"turn":1,"files":[{"path":"report.md"}]}`)},
		{Seq: 5, Time: 1_040, Type: "assistant/message", Data: json.RawMessage(`{"turn":1,"message":{"content":[{"type":"text","text":"完成"}]}}`)},
		{Seq: 6, Time: 2_000, Type: "turn/end", Data: json.RawMessage(`{"turn":1,"reason":{"kind":"completed"}}`)},
	} {
		conv.Apply(ev)
	}
	var keys []string
	for _, row := range a.transcriptRows(conv) {
		keys = append(keys, row.key())
	}
	if want := []string{"e2.0", "e5.0", "e3.0", "e4.0"}; !slices.Equal(keys, want) {
		t.Fatalf("transcript rows: got %v, want %v", keys, want)
	}
}

func TestTurnDurationLabel(t *testing.T) {
	for _, tc := range []struct {
		start, end int64
		want       string
	}{
		{0, 500, "查看本轮过程"},
		{2_000, 1_000, "查看本轮过程"},
		{1_000, 1_999, "用时 0 秒"},
		{1_000, 60_999, "用时 59 秒"},
		{1_000, 61_000, "用时 1 分 0 秒"},
		{1_000, 69_000, "用时 1 分 8 秒"},
	} {
		if got := turnDurationLabel(client.TurnTiming{Started: tc.start, Ended: tc.end}); got != tc.want {
			t.Errorf("timing %d–%d = %q, want %q", tc.start, tc.end, got, tc.want)
		}
	}
}

func TestProcessPromptAndNeutralSummary(t *testing.T) {
	a := newDesktop("", "")
	conv := client.NewConversation("s")
	conv.TurnTimings = map[int]client.TurnTiming{1: {Started: 1000, StartSeq: 1, Ended: 4200, Completed: true}}
	conv.Items = []*client.Item{
		{Key: "e2.0", Kind: client.ItemNotice},
		{Key: "e3.0", Kind: client.ItemUser},
		{Key: "e4.0", Turn: 1, Kind: client.ItemTool, Tool: &client.ToolCall{Status: client.ToolFailed}},
		{Key: "e5.0", Kind: client.ItemUser},
		{Key: "e6.0", Turn: 1, Kind: client.ItemTool, Tool: &client.ToolCall{Status: client.ToolDone}},
		{Key: "e7.0", Turn: 1, Kind: client.ItemAssistant},
	}
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, row := range a.transcriptRows(conv) {
			got = append(got, row.key())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	check("e3.0", "turn:e7.0", "e5.0", "e7.0")
	group := a.transcriptRows(conv)[1].group
	if group.title() != "用时 3 秒 · 2 次操作" {
		t.Fatal(group.title())
	}
	a.expandedTurns[group.key] = true
	a.threadDisplay = transcriptDisplay{}
	check("e3.0", "turn:e7.0", "e2.0", "e4.0", "e5.0", "e6.0", "e7.0")
	if got := (&turnGroup{timing: group.timing}).title(); got != "用时 3 秒" {
		t.Fatal(got)
	}
}
