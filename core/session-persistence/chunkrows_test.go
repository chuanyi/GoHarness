package persistence

// chunk-row 打包回归：打包行是存储编码，读取无损展开（dsh chunk-rows
// 契约）；旧文件（逐行编码）双模式读取。

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/klauspost/compress/zstd"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/llm/llm"
)

// chunkEvent 构造一个助手流事件（data = {turn, step, chunk}）。
func chunkEvent(turn, step int, chunk map[string]any) session.Event {
	return session.Event{
		Seq:  0, // appendChecked 后会被 store 重新编号
		Type: "assistant/chunk",
		Data: map[string]any{"turn": int64(turn), "step": int64(step), "chunk": chunk},
	}
}

// buildStreamSession 建一个真实形状的混合流：text run（5，打包）、
// 边界事件、短 run（2，不打包）、tool-call run（4，打包，id/name 只在
// 首成员）。返回 store、session 与期望行数（header 之外）。
func buildStreamSession(t *testing.T, dir string) (*Store, *session.Store, *session.Session, int) {
	t.Helper()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	store := session.NewStore(ctx)
	sess := store.Prepare("stream_1", session.PrepareOptions{})
	st.track(sess)
	st.markDirty("stream_1")

	sess.Append("step/start", map[string]any{"turn": 1, "step": 0})
	sess.Append("turn/start", map[string]any{"turn": 1})
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkBlockStart, "index": 0, "blockType": llm.BlockText,
	}})
	for i := 0; i < 5; i++ {
		sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
			"type": llm.ChunkTextDelta, "index": 0, "blockType": llm.BlockText,
			"text": fmt.Sprintf("token-%d", i),
		}})
	}
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkBlockEnd, "index": 0, "blockType": llm.BlockText,
		"block": map[string]any{"type": llm.BlockText, "text": "token-0token-1token-2token-3token-4"},
	}})
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkUsage, "index": 0, "usage": map[string]any{"inputTokens": 3, "outputTokens": 5},
	}})
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkFinish, "index": 0, "reason": llm.FinishStop,
	}})
	// 短 run：2 个 delta 低于 MIN_RUN，保持逐行。
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkTextDelta, "index": 0, "blockType": llm.BlockText, "text": "a",
	}})
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkTextDelta, "index": 0, "blockType": llm.BlockText, "text": "b",
	}})
	// tool-call run：首成员带 id/name，后续只有 argumentsDelta。
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkBlockStart, "index": 1, "blockType": llm.BlockToolCall,
	}})
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkToolCallDelta, "index": 1, "blockType": llm.BlockToolCall,
		"id": "call_1", "name": "bash", "argumentsDelta": `{"cmd":"e`,
	}})
	for i := 0; i < 3; i++ {
		sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
			"type": llm.ChunkToolCallDelta, "index": 1, "blockType": llm.BlockToolCall,
			"argumentsDelta": fmt.Sprintf("cho-%d", i),
		}})
	}
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkBlockEnd, "index": 1, "blockType": llm.BlockToolCall,
		"block": map[string]any{"type": llm.BlockToolCall, "toolCallId": "call_1", "callName": "bash", "arguments": "{}"},
	}})
	sess.Append("assistant/message", map[string]any{"turn": 1, "step": 0, "message": map[string]any{"id": "m1", "role": "assistant"}})
	sess.Append("step/end", map[string]any{"turn": 1, "step": 0})

	// 事件数：step/start,turn/start + (1+5+1+1+1) + 2 + (1+4+1) + msg + step/end
	// = 2 + 9 + 2 + 6 + 2 = 21；打包后行数（header 之外）：
	// step/start,turn/start (2) + block-start (1) + text 打包行 (1) +
	// block-end,usage,finish (3) + 短 run (2) + tool block-start (1) +
	// tool 打包行 (1) + tool block-end (1) + msg,step/end (2) = 14。
	return st, store, sess, 14
}

func TestChunkRowPackingRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, _, sess, wantLines := buildStreamSession(t, dir)

	if err := st.Checkpoint("stream_1"); err != nil {
		t.Fatal(err)
	}

	// 物理行数 < 事件数（打包生效）。
	f, err := os.Open(st.FilePath("stream_1"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	lines := 0
	for sc.Scan() {
		lines++
	}
	if err = sc.Err(); err != nil {
		t.Fatal(err)
	}
	if lines != wantLines+1 { // +header
		t.Fatalf("physical lines = %d, want %d (header included)", lines, wantLines+1)
	}

	// 无损：展开后与内存事件逐一相等；且打包行类型永不进入事件。
	loaded, err := st.Load("stream_1")
	if err != nil {
		t.Fatal(err)
	}
	got, want := loaded.Events(), sess.Events()
	if len(got) != len(want) {
		t.Fatalf("expanded %d events, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i].Type != want[i].Type || got[i].Time != want[i].Time {
			t.Fatalf("event %d: type/time differ: got %s@%d want %s@%d", i, got[i].Type, got[i].Time, want[i].Type, want[i].Time)
		}
		if !reflect.DeepEqual(got[i].Data, want[i].Data) {
			t.Fatalf("event %d data differs after round-trip:\n got  %#v\n want %#v", i, got[i].Data, want[i].Data)
		}
	}
	for _, ev := range got {
		if isChunkRowType(ev.Type) {
			t.Fatalf("packed row type %q leaked into Session.events", ev.Type)
		}
	}
}

// TestChunkRowLegacyFileLoads 旧格式（逐行编码）文件照常读取——双模式
// 识别，无需数据迁移。
func TestChunkRowLegacyFileLoads(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	st := NewStore(ctx, dir)
	store := session.NewStore(ctx)
	sess := store.Prepare("legacy_1", session.PrepareOptions{})
	sess.Append("turn/start", map[string]any{"turn": 1})
	sess.Append("assistant/chunk", map[string]any{"turn": 1, "step": 0, "chunk": map[string]any{
		"type": llm.ChunkTextDelta, "index": 0, "blockType": llm.BlockText, "text": "hi",
	}})

	// 手工写旧格式：header 一行 + 每事件一行（无打包行）。
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(sess.Header())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fmt.Fprintf(zw, "%s\n", header); err != nil {
		t.Fatal(err)
	}
	for _, ev := range sess.Events() {
		line, lineErr := json.Marshal(ev)
		if lineErr != nil {
			t.Fatal(lineErr)
		}
		if _, err = fmt.Fprintf(zw, "%s\n", line); err != nil {
			t.Fatal(err)
		}
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(st.FilePath("legacy_1"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := st.Load("legacy_1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Events(), sess.Events()) {
		t.Fatalf("legacy file round-trip differs:\n got  %#v\n want %#v", loaded.Events(), sess.Events())
	}
}

// TestPackChunkRunsBoundaries 直接验证 run 边界：block 边界与短 run
// 逐行，长 run 打包，非 chunk 事件永不打入 run。
func TestPackChunkRunsBoundaries(t *testing.T) {
	text := func(text string) session.Event {
		return chunkEvent(1, 0, map[string]any{
			"type": llm.ChunkTextDelta, "index": 0, "blockType": llm.BlockText, "text": text,
		})
	}
	other := func() session.Event {
		return session.Event{Type: "user/message", Data: map[string]any{"id": "m1"}}
	}
	events := []session.Event{
		text("a"), text("b"), // run 2 < MIN_RUN
		other(),                                    // 打断
		text("c"), text("d"), text("e"), text("f"), // run 4 → 打包
	}
	lines := packChunkRuns(events)
	if len(lines) != 4 { // 2 单行 + 1 其他 + 1 打包行
		t.Fatalf("lines = %d, want 4", len(lines))
	}
	if lines[0].event != 0 || lines[1].event != 1 || lines[2].event != 2 {
		t.Fatalf("short run / other must stay per-line: %+v", lines)
	}
	if lines[3].run == nil || lines[3].run.start != 3 || lines[3].run.end != 7 {
		t.Fatalf("long run must pack [3,7): %+v", lines[3])
	}
}
