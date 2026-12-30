package session

// Surface layer on top of the session event log (dsh-session/surface port):
// an ordered view of events that produce LLM messages. The append-only log
// remains the source of truth; replace operations (compaction checkpoints)
// shadow a prior surface range in place.
//
// Wire shapes (dsh): surfaceOp is "append" or {op:"replace",start,end}
// (exactly three keys); replace events must carry sourceEventSeqs covering
// every shadowed node. The fold validates each transition before admission:
// a violated invariant rejects the append, never corrupts the fold.

import (
	"encoding/json"
	"errors"
	"fmt"

	"go-harness/util/losslessjson"
)

// SurfaceOp is one surface operation marker (dsh SurfaceOp union).
type SurfaceOp struct {
	Append  bool // wire: "append"
	Replace bool // wire: {op:"replace",startSeq,endSeq}
	Start   int64
	End     int64
}

var errBadSurfaceOp = errors.New("session: invalid surfaceOp")

// MarshalJSON renders the dsh wire union.
func (op SurfaceOp) MarshalJSON() ([]byte, error) {
	if op.Append {
		return []byte(`"append"`), nil
	}
	if !op.Replace {
		return []byte(`null`), nil
	}
	return json.Marshal(map[string]any{"op": "replace", "startSeq": op.Start, "endSeq": op.End})
}

// UnmarshalJSON accepts exactly the dsh wire union: the string "append" or a
// three-key {op,startSeq,endSeq} replace object. JSON null is the zero op (absent
// marker on non-surface events).
func (op *SurfaceOp) UnmarshalJSON(raw []byte) error {
	*op = SurfaceOp{}
	if string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s != "append" {
			return fmt.Errorf("%w: unknown string %q", errBadSurfaceOp, s)
		}
		op.Append = true
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("%w: %v", errBadSurfaceOp, err)
	}
	if len(m) != 3 || m["op"] != "replace" {
		return fmt.Errorf("%w: replace must be exactly {op,startSeq,endSeq}", errBadSurfaceOp)
	}
	start, ok1 := m["startSeq"].(float64)
	end, ok2 := m["endSeq"].(float64)
	if !ok1 || !ok2 || start < 0 || end < 0 || start != float64(int64(start)) || end != float64(int64(end)) {
		return fmt.Errorf("%w: replace startSeq/endSeq must be non-negative integers", errBadSurfaceOp)
	}
	op.Replace = true
	op.Start = int64(start)
	op.End = int64(end)
	return nil
}

// surfaceEligibleTypes can join the model-visible surface (dsh
// SURFACE_EVENT_TYPES).
var surfaceEligibleTypes = map[string]bool{
	"user/message":      true,
	"assistant/message": true,
	"tool/result":       true,
	// system/message is the durable system-prompt carrier (dsh
	// createSystemMessage, packages/core/agent-loop/src/agent.ts:371).
	// Without surface-op admission the front-end Trajectory's
	// buildViewNode gate
	// (ui-trajectory/.../trajectory-request-header-definition.ts:84)
	// and the Chat system-message Definition refuse to render the
	// system-prompt card — the symptom was "本次请求没有系统提示词".
	// The fold still keeps the seq in s.surface.nodes; Surface() in
	// session.go explicitly skips system/message from the LLM-visible
	// Messages list (the agent loop forwards Options.System to the
	// provider separately).
	"system/message": true,
}

// surfaceState is the incremental fold (dsh SurfaceManager state subset).
type surfaceState struct {
	nodes             []int64
	replaceGeneration int
}

// foldAppend validates and applies one surface-eligible event's operation
// against the current fold (dsh planSurfaceEvent + applySurfacePlan).
func (st *surfaceState) foldAppend(ev Event) error {
	if !surfaceEligibleTypes[ev.Type] {
		if !ev.SurfaceOp.isZero() {
			return fmt.Errorf("session: event %q is not surface-eligible and cannot carry surfaceOp", ev.Type)
		}
		if len(ev.SourceEventSeqs) > 0 {
			return fmt.Errorf("session: event %q is not surface-eligible and cannot carry sourceEventSeqs", ev.Type)
		}
		return nil
	}
	if ev.SurfaceOp.Append {
		st.nodes = append(st.nodes, ev.Seq)
		return nil
	}
	if !ev.SurfaceOp.Replace {
		return fmt.Errorf("session: event %q is surface-eligible and requires a surfaceOp marker", ev.Type)
	}
	startIdx, endIdx := -1, -1
	for i, seq := range st.nodes {
		if seq == ev.SurfaceOp.Start {
			startIdx = i
		}
		if seq == ev.SurfaceOp.End {
			endIdx = i
		}
	}
	if startIdx == -1 {
		return fmt.Errorf("session: surface replace: start seq %d not found in surface", ev.SurfaceOp.Start)
	}
	if endIdx == -1 {
		return fmt.Errorf("session: surface replace: end seq %d not found in surface", ev.SurfaceOp.End)
	}
	if startIdx > endIdx {
		return fmt.Errorf("session: surface replace: start seq %d (index %d) is after end seq %d (index %d)",
			ev.SurfaceOp.Start, startIdx, ev.SurfaceOp.End, endIdx)
	}
	shadowed := append([]int64(nil), st.nodes[startIdx:endIdx+1]...)
	// sourceEventSeqs 必须覆盖每一个被遮蔽节点（dsh assertProvenance）。
	sources := map[int64]bool{}
	for _, s := range ev.SourceEventSeqs {
		if s < 0 || s >= ev.Seq {
			return fmt.Errorf("session: surface replace: sourceEventSeqs must reference earlier events (got %d, current %d)", s, ev.Seq)
		}
		sources[s] = true
	}
	for _, seq := range shadowed {
		if !sources[seq] {
			return fmt.Errorf("session: surface replace: sourceEventSeqs must include every shadowed surface node; missing %d", seq)
		}
	}
	// 提交：区间换成新节点。
	st.nodes = append(st.nodes[:startIdx], append([]int64{ev.Seq}, st.nodes[endIdx+1:]...)...)
	st.replaceGeneration++
	return nil
}

func (op SurfaceOp) isZero() bool { return !op.Append && !op.Replace }

// MarshalJSON renders the dsh wire union. Zero ops marshal as null; the
// Event envelope omits the field entirely in that case (see
// Event.MarshalJSON) — dsh rejects a present-but-null marker.
func (ev Event) MarshalJSON() ([]byte, error) {
	var op *SurfaceOp
	if !ev.SurfaceOp.isZero() {
		op = &ev.SurfaceOp
	}
	var src []int64
	if len(ev.SourceEventSeqs) > 0 {
		src = ev.SourceEventSeqs
	}
	return json.Marshal(struct {
		Seq       int64              `json:"seq"`
		Time      int64              `json:"time"`
		Type      string             `json:"type"`
		Data      losslessjson.Value `json:"data"`
		SurfaceOp *SurfaceOp         `json:"surfaceOp,omitempty"`
		Sources   []int64            `json:"sourceEventSeqs,omitempty"`
	}{ev.Seq, ev.Time, ev.Type, ev.Data, op, src})
}
