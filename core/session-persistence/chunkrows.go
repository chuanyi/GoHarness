package persistence

// chunk-row 打包（dsh chunk-rows.ts 的 Go 移植）：流式 delta chunk 的
// JSON 信封远大于载荷（dsh 实测 ~56×），存储边界把连续同类同 block 的
// delta run 打包成一行（MIN_RUN=3），读取时无损展开回原始事件。
// 打包行是存储编码词汇，永不进入 Session.events（dsh 契约）；block
// 边界（block-start/block-end/usage/finish）与任何未知形状保持一事件
// 一行。旧文件（无打包行）天然等价于 packChunks:false 编码，读取
// 双模式识别，无需数据迁移。

import (
	"encoding/json"
	"fmt"

	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// 打包行类型（存储专用 tag，slash-less——dsh 打包行的裸类型名）。
const (
	rowTextChunks      = "text-chunks"
	rowReasoningChunks = "reasoning-chunks"
	rowToolCallChunks  = "tool-call-chunks"

	// minChunkRun 是 dsh MIN_RUN：连续 delta 少于 3 个不打包（信封
	// 不划算）。
	minChunkRun = 3
)

// chunkClass is one packable delta class (dsh classify).
type chunkClass string

const (
	classText      chunkClass = "text"
	classReasoning chunkClass = "reasoning"
	classToolCall  chunkClass = "tool-call"
)

// isChunkRowType reports whether a stored line type is a packed row.
func isChunkRowType(typ string) bool {
	switch typ {
	case rowTextChunks, rowReasoningChunks, rowToolCallChunks:
		return true
	}
	return false
}

func rowTypeOf(class chunkClass) string {
	switch class {
	case classText:
		return rowTextChunks
	case classReasoning:
		return rowReasoningChunks
	}
	return rowToolCallChunks
}

// classify maps one event to (class, blockKey, ok) — the dsh classify
// whitelist. Only pure deltas qualify; the event data must be exactly
// {turn, step, chunk}, and the chunk's key set a subset of the class's
// vocabulary (tool-call 流的 id/name 只出现在首 delta，键集逐成员收缩，
// 严格等长会切断 run)。tool-call 成员逐对象存 chunks[]，无字段提升，
// 子集校验无损；text/reasoning 提升 texts[]，键集 ⊆ {type,index,
// blockType,text} 且 text 恒在，展开重建逐成员精确。
func classify(ev session.Event) (chunkClass, string, bool) {
	if ev.Type != "assistant/chunk" {
		return "", "", false
	}
	data, ok := ev.Data.(map[string]any)
	if !ok || len(data) != 3 || data["turn"] == nil || data["step"] == nil {
		return "", "", false
	}
	chunk, ok := data["chunk"].(map[string]any)
	if !ok {
		return "", "", false
	}
	typ, _ := chunk["type"].(string)
	var class chunkClass
	var required []string
	var allowed []string
	switch typ {
	case llm.ChunkTextDelta:
		class = classText
		required = []string{"index", "text"}
		allowed = []string{"type", "index", "blockType", "text"}
	case llm.ChunkReasoningDelta:
		class = classReasoning
		required = []string{"index", "text"}
		allowed = []string{"type", "index", "blockType", "text"}
	case llm.ChunkToolCallDelta:
		class = classToolCall
		required = []string{"index", "argumentsDelta"}
		allowed = []string{"type", "index", "blockType", "id", "name", "argumentsDelta"}
	default:
		return "", "", false // block 边界 / usage / finish / 未知变体
	}
	for k := range chunk {
		found := false
		for _, a := range allowed {
			if k == a {
				found = true
				break
			}
		}
		if !found {
			return "", "", false // 未知键破坏精确形状
		}
	}
	for _, k := range required {
		if chunk[k] == nil {
			return "", "", false
		}
	}
	index, ok := losslessjson.Int(chunk["index"])
	if !ok {
		return "", "", false
	}
	blockType, _ := chunk["blockType"].(string)
	return class, fmt.Sprintf("%d|%s", index, blockType), true
}

// storageLine is one physical line of the log: either one event (index
// into the snapshot) or one packed run.
type storageLine struct {
	event int // -1 when packed
	run   *packedRun
}

// packedRun is a packable consecutive delta run [start, end).
type packedRun struct {
	class chunkClass
	start int
	end   int
}

// packChunkRuns walks the event snapshot and yields storage lines: runs of
// >= minChunkRun consecutive same-class same-block deltas become one packed
// row; everything else stays one event per line (dsh packChunkRuns — pure,
// lossless, cross-flush safe by construction since runs never span batch
// boundaries here).
func packChunkRuns(events []session.Event) []storageLine {
	lines := make([]storageLine, 0, len(events))
	i := 0
	for i < len(events) {
		class, key, ok := classify(events[i])
		if !ok {
			lines = append(lines, storageLine{event: i})
			i++
			continue
		}
		j := i + 1
		for j < len(events) {
			c2, k2, ok2 := classify(events[j])
			if !ok2 || c2 != class || k2 != key {
				break
			}
			j++
		}
		if j-i >= minChunkRun {
			lines = append(lines, storageLine{event: -1, run: &packedRun{class: class, start: i, end: j}})
		} else {
			for k := i; k < j; k++ {
				lines = append(lines, storageLine{event: k})
			}
		}
		i = j
	}
	return lines
}

// marshalChunkRow renders one packed run as its storage line. The envelope
// keeps seq/time of the first member; turn/step/index/blockType hoist to
// the row (constant across the run by classify's key equality), deltas
// travel as texts (text/reasoning) or full chunk objects (tool-call——
// id/name/argumentsDelta 逐成员变化，不预提取), times as deltas from the
// previous member (dsh dt array).
func marshalChunkRow(events []session.Event, r *packedRun) ([]byte, error) {
	first := events[r.start]
	fdata := first.Data.(map[string]any)
	fchunk := fdata["chunk"].(map[string]any)

	data := map[string]any{
		"turn":  fdata["turn"],
		"step":  fdata["step"],
		"count": int64(r.end - r.start),
		"index": fchunk["index"],
	}
	if bt, _ := fchunk["blockType"].(string); bt != "" {
		data["blockType"] = bt
	}
	dt := make([]int64, 0, r.end-r.start)
	var texts []string
	var chunks []any
	prev := first.Time
	for k := r.start; k < r.end; k++ {
		dt = append(dt, events[k].Time-prev)
		prev = events[k].Time
		chunk := events[k].Data.(map[string]any)["chunk"].(map[string]any)
		switch r.class {
		case classText, classReasoning:
			texts = append(texts, chunk["text"].(string))
		case classToolCall:
			chunks = append(chunks, chunk)
		}
	}
	switch r.class {
	case classText, classReasoning:
		data["texts"] = texts
	case classToolCall:
		data["chunks"] = chunks
	}
	data["dt"] = dt
	return json.Marshal(map[string]any{
		"seq":  first.Seq,
		"time": first.Time,
		"type": rowTypeOf(r.class),
		"data": data,
	})
}

// decodeChunkRow expands one packed row back to the exact original events
// (dsh decodeStorageRecord; corrupted rows fail loud).
func decodeChunkRow(baseSeq, baseTime int64, rowType string, raw json.RawMessage) ([]session.Event, error) {
	val, err := losslessjson.Unmarshal(raw)
	if err != nil {
		return nil, err
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("row data is not an object")
	}
	count, ok := losslessjson.Int(m["count"])
	if !ok || count <= 0 {
		return nil, fmt.Errorf("bad count")
	}
	dtv, ok := m["dt"].([]any)
	if !ok || len(dtv) != count {
		return nil, fmt.Errorf("dt length != count")
	}
	index, ok := m["index"]
	if !ok {
		return nil, fmt.Errorf("missing index")
	}
	var memberType string
	switch rowType {
	case rowReasoningChunks:
		memberType = llm.ChunkReasoningDelta
	case rowToolCallChunks:
		memberType = llm.ChunkToolCallDelta
	default:
		memberType = llm.ChunkTextDelta
	}
	var texts []string
	var chunks []any
	if rowType == rowToolCallChunks {
		c, ok := m["chunks"].([]any)
		if !ok || len(c) != count {
			return nil, fmt.Errorf("chunks length != count")
		}
		chunks = c
	} else {
		t, ok := m["texts"].([]any)
		if !ok || len(t) != count {
			return nil, fmt.Errorf("texts length != count")
		}
		for _, v := range t {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("text member is not a string")
			}
			texts = append(texts, s)
		}
	}
	out := make([]session.Event, 0, count)
	t := baseTime
	for i := 0; i < count; i++ {
		dt, ok := losslessjson.Int(dtv[i])
		if !ok {
			return nil, fmt.Errorf("bad dt member")
		}
		t += int64(dt)
		var chunk map[string]any
		if rowType == rowToolCallChunks {
			c, ok := chunks[i].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("chunk member is not an object")
			}
			chunk = c
		} else {
			chunk = map[string]any{"type": memberType, "index": index, "text": texts[i]}
			if bt, ok := m["blockType"]; ok {
				chunk["blockType"] = bt
			}
		}
		data := map[string]any{"turn": m["turn"], "step": m["step"], "chunk": chunk}
		out = append(out, session.Event{Seq: baseSeq + int64(i), Time: t, Type: "assistant/chunk", Data: data})
	}
	return out, nil
}
