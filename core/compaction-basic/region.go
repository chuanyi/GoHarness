package compactionbasic

// Surface retention selection and the shared log-recorded compaction
// transaction (dsh region.ts port). The transaction is the durable
// compaction lock: compaction/start opens it before any asynchronous work,
// compaction/end always closes it (with error on failure).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go-harness/core/compaction"
	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/crypto"
	"go-harness/util/losslessjson"
)

// selection is one validated inclusive span of current surface positions.
type selection struct {
	start        int64
	end          int64
	startIdx     int
	endIdx       int
	shadowedSeqs []int64
}

// summaryResult is one summarizer outcome plus call envelope.
type summaryResult struct {
	summary   []llm.ContentBlock
	rawOutput []llm.ContentBlock
	provider  string
	model     string
	maxTokens int
	usage     *llm.TokenUsage
}

// summarizeFunc runs the model-backed summary (dynamically dispatched for
// tests and the engine's own llm.stream hook).
type summarizeFunc func(messages []llm.Message, system string, tools []llm.ToolSchema, sessID string, signal context.Context) (summaryResult, error)

// compactRegion runs one compaction transaction (dsh compactSurfaceRegion).
// owner: "turn" encloses the marker pair in the open turn (automatic);
// "standalone" writes a null-owned bracket (manual, requires no open turn).
func compactRegion(
	sess *session.Session,
	start, end int64,
	owner string, // "turn" | "standalone"
	sourceCommandID string,
	summarize summarizeFunc,
	checkpoint func() error, // optional durability flush (manual path)
	signal context.Context,
) (*compaction.Result, error) {
	sel, err := validateRegion(sess, start, end)
	if err != nil {
		return nil, err
	}
	openTurn, unmatched := entryState(sess)
	if unmatched != nil {
		return nil, &compaction.ManualCompactionError{Code: compaction.CodeBusy, Err: fmt.Errorf("compaction: session compaction lock is already active (unmatched start at seq %d)", unmatched.Seq)}
	}
	turn := int64(-1)
	if owner == "turn" {
		if openTurn == nil {
			return nil, fmt.Errorf("compactRegion: no open turn — automatic compaction events must be enclosed in a turn")
		}
		turn = *openTurn
	} else {
		if openTurn != nil {
			return nil, &compaction.ManualCompactionError{Code: compaction.CodeBusy, Err: fmt.Errorf("manual compaction: the session already has an open turn")}
		}
	}

	id := newUUID()
	startEv := sess.Append("compaction/start", map[string]any{
		"compactionId": id,
		"turn":         turnOrNull(turn),
	})
	failure := func(stage string, cause error) (*compaction.Result, error) {
		sess.Append("compaction/end", map[string]any{
			"compactionId": id,
			"turn":         turnOrNull(turn),
			"error":        cause.Error(),
		})
		if owner == "standalone" {
			// 已分类的失败（如 changed）保持其类别；其余按阶段归类
			// （dsh throwManualFailure）。
			var me *compaction.ManualCompactionError
			if errors.As(cause, &me) {
				return nil, me
			}
			code := compaction.CodeSummary
			if stage == "commit" {
				code = compaction.CodeCommit
			}
			return nil, &compaction.ManualCompactionError{Code: code, Err: cause}
		}
		// 自动路径抛原始错误（dsh 行为）。
		var me *compaction.ManualCompactionError
		if errors.As(cause, &me) {
			return nil, me.Err
		}
		return nil, cause
	}

	// 1. Prepare: price the selection and build the summarization input.
	meas := measure(sess)
	selected := meas.nodes[sel.startIdx : sel.endIdx+1]
	if len(selected) != len(sel.shadowedSeqs) {
		return failure("summary", fmt.Errorf("compaction: selected surface changed before summarization began"))
	}
	for i, n := range selected {
		if n.seq != sel.shadowedSeqs[i] {
			return failure("summary", fmt.Errorf("compaction: selected surface changed before summarization began"))
		}
	}
	shadowedTokens := 0
	for _, n := range selected {
		shadowedTokens += n.tokens
	}
	system, tools, _, _, _ := compaction.RequestHeader(sess)
	messages := surfaceMessages(sess, sel.shadowedSeqs)

	// 2. Summarize (blocking, outside every waterfall).
	if signal != nil && signal.Err() != nil {
		return failure("summary", fmt.Errorf("compaction: canceled: %w", signal.Err()))
	}
	sum, err := summarize(messages, system, tools, sess.ID(), signal)
	if err != nil {
		return failure("summary", fmt.Errorf("compaction summarization failed: %w", err))
	}
	if signal != nil && signal.Err() != nil && owner == "standalone" {
		return failure("summary", fmt.Errorf("compaction: canceled: %w", signal.Err()))
	}

	// 3. Stability: the whole surface must be unchanged for automatic
	// transactions (the request that triggered pressure built on it); a
	// standalone manual transaction requires only its selected span stable.
	current := measure(sess)
	if owner == "turn" {
		if len(current.nodes) != len(meas.nodes) {
			return failure("summary", fmt.Errorf("compaction: session surface changed during summarization"))
		}
		for i := range current.nodes {
			if current.nodes[i] != meas.nodes[i] {
				return failure("summary", fmt.Errorf("compaction: session surface changed during summarization"))
			}
		}
	} else {
		if cur, err := validateRegion(sess, start, end); err != nil || !equalSeqs(cur.shadowedSeqs, sel.shadowedSeqs) {
			if err == nil {
				err = fmt.Errorf("compaction: the selected span changed during summarization")
			}
			return failure("summary", &compaction.ManualCompactionError{Code: compaction.CodeChanged, Err: fmt.Errorf("compaction: the selected span changed during summarization: %w", err)})
		}
	}

	// 4. Frame + shrink check.
	checkpointMsg := llm.NewMessage(
		llm.RoleUser,
		compaction.FrameSummary(sum.summary),
		compaction.CheckpointSource(id, sourceCommandID),
	)
	framedTokens := estimateMessage(checkpointMsg)
	if framedTokens >= shadowedTokens {
		return failure("summary", fmt.Errorf("summary is not smaller than the shadowed content (%d estimated framed tokens >= %d)", framedTokens, shadowedTokens))
	}

	// 5. Commit: summary record + replacement body + close, synchronously.
	summaryEv := sess.Append("compaction/summary", map[string]any{
		"compactionId":       id,
		"summary":            sum.summary,
		"rawOutput":          sum.rawOutput,
		"llmStreamCall":      true,
		"shadowedRange":      map[string]any{"start": start, "end": end},
		"shadowedSeqs":       sel.shadowedSeqs,
		"shadowedTokenCount": shadowedTokens,
		"provider":           sum.provider,
		"model":              sum.model,
		"maxTokens":          sum.maxTokens,
		"usage":              sum.usage,
	})
	sources := make([]int64, 0, len(sel.shadowedSeqs)+2)
	sources = append(sources, startEv.Seq, summaryEv.Seq)
	sources = append(sources, sel.shadowedSeqs...)
	if _, err := sess.AppendSurface("user/message", checkpointMsg,
		session.SurfaceOp{Replace: true, Start: start, End: end}, sources); err != nil {
		return failure("commit", fmt.Errorf("compaction: replacement append failed: %w", err))
	}
	endEv := sess.Append("compaction/end", map[string]any{
		"compactionId": id,
		"turn":         turnOrNull(turn),
	})

	if owner == "standalone" && checkpoint != nil {
		if err := checkpoint(); err != nil {
			return nil, &compaction.ManualCompactionError{Code: compaction.CodePersistence, Err: fmt.Errorf("manual compaction durability checkpoint failed: %w", err)}
		}
	}

	res := &compaction.Result{
		CompactionID:       id,
		SourceCommandID:    sourceCommandID,
		StartSeq:           startEv.Seq,
		SummarySeq:         summaryEv.Seq,
		EndSeq:             endEv.Seq,
		Summary:            sum.summary,
		ShadowedSeqs:       sel.shadowedSeqs,
		ShadowedTokenCount: shadowedTokens,
	}
	res.ShadowedRange.Start = start
	res.ShadowedRange.End = end
	return res, nil
}

func turnOrNull(turn int64) any {
	if turn < 0 {
		return nil
	}
	return turn
}

// validateRegion validates one requested surface-position span (dsh
// validateSurfaceRegion): both edges must be current surface nodes, in
// order, on balanced pairing cuts.
func validateRegion(sess *session.Session, start, end int64) (*selection, error) {
	nodes := sess.SurfaceNodes()
	startIdx, endIdx := -1, -1
	for i, seq := range nodes {
		if seq == start {
			startIdx = i
		}
		if seq == end {
			endIdx = i
		}
	}
	if startIdx == -1 {
		return nil, fmt.Errorf("compactRegion: start seq %d not found in surface", start)
	}
	if endIdx == -1 {
		return nil, fmt.Errorf("compactRegion: end seq %d not found in surface", end)
	}
	if startIdx > endIdx {
		return nil, fmt.Errorf("compactRegion: start seq %d (position %d) is after end seq %d (position %d) on the surface", start, startIdx, end, endIdx)
	}
	if ok, err := compaction.ToolPairingBalancedBefore(sess, start); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("compactRegion: start seq %d is not a balanced boundary (would split a step's tool-call/result pair)", start)
	}
	if ok, err := compaction.ToolPairingBalancedAfter(sess, end); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("compactRegion: end seq %d is not a balanced boundary (would split a step, or the step is still open)", end)
	}
	return &selection{start: start, end: end, startIdx: startIdx, endIdx: endIdx, shadowedSeqs: append([]int64(nil), nodes[startIdx:endIdx+1]...)}, nil
}

// selectCompactableRange resolves the next head-anchored range while
// retaining a priced recent tail and never splitting a tool-call/result
// pair (dsh selectCompactableRange).
func selectCompactableRange(sess *session.Session, m measurement, retainTokens int) (*selection, error) {
	if len(m.nodes) == 0 {
		return nil, nil
	}
	surfaceNodes := sess.SurfaceNodes()
	if len(surfaceNodes) != len(m.nodes) {
		return nil, fmt.Errorf("compaction: token-meter surface does not match the current session surface")
	}
	for i := range surfaceNodes {
		if surfaceNodes[i] != m.nodes[i].seq {
			return nil, fmt.Errorf("compaction: token-meter surface does not match the current session surface")
		}
	}
	accumulated := 0
	keepFromIdx := len(m.nodes)
	for i := len(m.nodes) - 1; i >= 0; i-- {
		accumulated += m.nodes[i].tokens
		keepFromIdx = i
		if accumulated >= retainTokens {
			break
		}
	}
	if keepFromIdx == 0 {
		return nil, nil
	}
	for keepFromIdx > 0 {
		ok, err := compaction.ToolPairingBalancedBefore(sess, surfaceNodes[keepFromIdx])
		if err != nil {
			return nil, err
		}
		if ok {
			break
		}
		keepFromIdx--
	}
	if keepFromIdx == 0 {
		return nil, nil
	}
	return &selection{
		start:        surfaceNodes[0],
		end:          surfaceNodes[keepFromIdx-1],
		startIdx:     0,
		endIdx:       keepFromIdx - 1,
		shadowedSeqs: append([]int64(nil), surfaceNodes[:keepFromIdx]...),
	}, nil
}

// entryState inspects the latest turn and compaction boundaries (dsh
// inspectCompactionEntryState, without the end-seed boundary go-harness
// has no constructor seed for). The newest compaction boundary decides:
// an end closes everything before it, an unmatched start holds the lock.
func entryState(sess *session.Session) (openTurn *int64, unmatched *session.Event) {
	events := sess.Events()
	compactionDecided := false
	turnDecided := false
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if !compactionDecided {
			switch ev.Type {
			case "compaction/start":
				unmatched = &events[i]
				compactionDecided = true
			case "compaction/end":
				compactionDecided = true // 闭合：更早的 start 由其关闭
			}
		}
		if !turnDecided {
			switch ev.Type {
			case "turn/start":
				var d struct {
					Turn int64 `json:"turn"`
				}
				if decodeEvent(ev, &d) {
					t := d.Turn
					openTurn = &t
				}
				turnDecided = true
			case "turn/end":
				turnDecided = true
			}
		}
		if compactionDecided && turnDecided {
			break
		}
	}
	return openTurn, unmatched
}

// surfaceMessages derives the model-facing messages of a span in surface
// order (dsh buildSummarizationInput region slice).
func surfaceMessages(sess *session.Session, seqs []int64) []llm.Message {
	events := sess.Events()
	out := make([]llm.Message, 0, len(seqs))
	for _, seq := range seqs {
		if seq < 0 || seq >= int64(len(events)) {
			continue
		}
		if msg, ok := deriveMessage(events[seq]); ok {
			out = append(out, msg)
		}
	}
	return out
}

func equalSeqs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// newUUID generates a UUIDv4 string (dsh randomUUID compaction identity).
func newUUID() string { return crypto.RandomUUID() }

// decodeEvent unmarshals a log event's data into v (losslessly).
func decodeEvent(ev session.Event, v any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}
