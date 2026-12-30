package goal

import (
	"encoding/json"
	"fmt"
)

// SnapshotChangeMeta is the durable payload of a non-clear goal/change
// event (dsh GoalSnapshotChangeMeta). It carries the post-mutation
// snapshot plus the values derived from the session log at commit time
// (roundsStarted, createdAt, updatedAt).
type SnapshotChangeMeta struct {
	Kind          string        `json:"kind"`      // always "goal/change"
	Version       int           `json:"version"`   // always 1
	Operation     GoalOperation `json:"operation"` // create|edit|pause|resume|complete|block
	Goal          GoalSnapshot  `json:"goal"`
	RoundsStarted int           `json:"roundsStarted"`
	CreatedAt     int64         `json:"createdAt"`
	UpdatedAt     int64         `json:"updatedAt"`
}

// ClearChangeMeta is the durable payload of a clear goal/change event
// (dsh GoalClearChangeMeta). It carries only the tombstone ref (whose
// revision is one past the cleared snapshot's revision) and the
// cleared-at timestamp.
type ClearChangeMeta struct {
	Kind      string        `json:"kind"`      // always "goal/change"
	Version   int           `json:"version"`   // always 1
	Operation GoalOperation `json:"operation"` // always "clear"
	Cleared   GoalRef       `json:"cleared"`
	ClearedAt int64         `json:"clearedAt"`
}

// decodeSnapshotChange parses the losslessjson-friendly event data into
// a SnapshotChangeMeta. Returns a GoalError with code=version-mismatch
// or inconsistent when the event payload is malformed.
//
// We hand-roll the decode (no JSON roundtrip) because the wire shape is
// flat (dsh GoalSnapshot extends GoalRef flat — id and revision are
// sibling keys of objective/phase/maxGoalRounds, not nested under
// "ref"). A JSON roundtrip would require bespoke UnmarshalJSON on every
// goal type to keep that flat shape; the direct map walk is shorter and
// matches losslessjson's lossless numeric preservation.
func decodeSnapshotChange(data any) (*SnapshotChangeMeta, error) {
	raw, ok := data.(map[string]any)
	if !ok {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change snapshot data must be a JSON object", nil)
	}
	if v, _ := raw["kind"].(string); v != SessionEventType {
		return nil, NewGoalError(GoalErrInconsistent,
			fmt.Sprintf("goal event kind=%q, want %q", v, SessionEventType), nil)
	}
	if !versionMatches(raw["version"]) {
		return nil, NewGoalError(GoalErrVersionMismatch,
			fmt.Sprintf("goal event version=%v, want %d", raw["version"], SessionEventVersion), nil)
	}
	op, err := decodeString(raw["operation"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change operation must be a string", err)
	}
	goalOp := GoalOperation(op)
	if goalOp == GoalOpClear {
		return nil, NewGoalError(GoalErrInconsistent,
			"snapshot change must not carry operation=clear", nil)
	}
	goalAny, ok := raw["goal"].(map[string]any)
	if !ok {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change snapshot data must carry a goal object", nil)
	}
	snap, err := decodeSnapshot(goalAny)
	if err != nil {
		return nil, err
	}
	roundsStarted, err := decodeInt(raw["roundsStarted"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change roundsStarted must be an integer", err)
	}
	createdAt, err := decodeInt64(raw["createdAt"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change createdAt must be an integer", err)
	}
	updatedAt, err := decodeInt64(raw["updatedAt"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change updatedAt must be an integer", err)
	}
	return &SnapshotChangeMeta{
		Kind:          SessionEventType,
		Version:       SessionEventVersion,
		Operation:     goalOp,
		Goal:          snap,
		RoundsStarted: roundsStarted,
		CreatedAt:     createdAt,
		UpdatedAt:     updatedAt,
	}, nil
}

// decodeSnapshot reads one GoalSnapshot from the wire map. The wire
// shape is flat: id, revision, objective, phase, blockedReason?,
// maxGoalRounds. Losslessjson may surface numerics as json.Number;
// strings stay strings.
func decodeSnapshot(m map[string]any) (GoalSnapshot, error) {
	id, err := decodeString(m["id"])
	if err != nil {
		return GoalSnapshot{}, NewGoalError(GoalErrInconsistent,
			"goal snapshot id must be a string", err)
	}
	revision, err := decodeInt(m["revision"])
	if err != nil {
		return GoalSnapshot{}, NewGoalError(GoalErrInconsistent,
			"goal snapshot revision must be an integer", err)
	}
	objective, err := decodeString(m["objective"])
	if err != nil {
		return GoalSnapshot{}, NewGoalError(GoalErrInconsistent,
			"goal snapshot objective must be a string", err)
	}
	phase, err := decodeString(m["phase"])
	if err != nil {
		return GoalSnapshot{}, NewGoalError(GoalErrInconsistent,
			"goal snapshot phase must be a string", err)
	}
	maxRounds, err := decodeInt(m["maxGoalRounds"])
	if err != nil {
		return GoalSnapshot{}, NewGoalError(GoalErrInconsistent,
			"goal snapshot maxGoalRounds must be an integer", err)
	}
	var blocked *GoalBlockReason
	if raw, ok := m["blockedReason"]; ok && raw != nil {
		brAny, ok := raw.(map[string]any)
		if !ok {
			return GoalSnapshot{}, NewGoalError(GoalErrInconsistent,
				"goal snapshot blockedReason must be an object", nil)
		}
		br, err := decodeBlockReason(brAny)
		if err != nil {
			return GoalSnapshot{}, err
		}
		blocked = &br
	}
	return GoalSnapshot{
		Ref:           GoalRef{ID: GoalId(id), Revision: revision},
		Objective:     objective,
		Phase:         GoalPhase(phase),
		BlockedReason: blocked,
		MaxGoalRounds: maxRounds,
	}, nil
}

func decodeBlockReason(m map[string]any) (GoalBlockReason, error) {
	code, err := decodeString(m["code"])
	if err != nil {
		return GoalBlockReason{}, NewGoalError(GoalErrInconsistent,
			"goal blockedReason code must be a string", err)
	}
	msg, err := decodeString(m["message"])
	if err != nil {
		return GoalBlockReason{}, NewGoalError(GoalErrInconsistent,
			"goal blockedReason message must be a string", err)
	}
	return GoalBlockReason{Code: code, Message: msg}, nil
}

func decodeString(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case json.Number:
		return x.String(), nil
	case nil:
		return "", nil
	}
	return "", fmt.Errorf("not a string: %T", v)
}

func decodeInt(v any) (int, error) {
	switch x := v.(type) {
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case float64:
		return int(x), nil
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return 0, err
		}
		return int(n), nil
	}
	return 0, fmt.Errorf("not an integer: %T", v)
}

func decodeInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int:
		return int64(x), nil
	case int64:
		return x, nil
	case float64:
		return int64(x), nil
	case json.Number:
		return x.Int64()
	}
	return 0, fmt.Errorf("not an integer: %T", v)
}

// versionMatches reports whether v equals SessionEventVersion across
// the numeric shapes the wire / in-memory layers can produce
// (losslessjson decodes numbers as json.Number; encoding/json uses
// float64; Go literals use int).
func versionMatches(v any) bool {
	switch x := v.(type) {
	case int:
		return x == SessionEventVersion
	case int32:
		return int(x) == SessionEventVersion
	case int64:
		return int(x) == SessionEventVersion
	case float32:
		return int(x) == SessionEventVersion
	case float64:
		return int(x) == SessionEventVersion
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return false
		}
		return int(n) == SessionEventVersion
	}
	return false
}

// decodeClearChange parses a clear event's payload.
func decodeClearChange(data any) (*ClearChangeMeta, error) {
	raw, ok := data.(map[string]any)
	if !ok {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change clear data must be a JSON object", nil)
	}
	if v, _ := raw["kind"].(string); v != SessionEventType {
		return nil, NewGoalError(GoalErrInconsistent,
			fmt.Sprintf("goal event kind=%q, want %q", v, SessionEventType), nil)
	}
	if !versionMatches(raw["version"]) {
		return nil, NewGoalError(GoalErrVersionMismatch,
			fmt.Sprintf("goal event version=%v, want %d", raw["version"], SessionEventVersion), nil)
	}
	clearedAny, ok := raw["cleared"].(map[string]any)
	if !ok {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change clear data must carry a cleared ref object", nil)
	}
	refID, err := decodeString(clearedAny["id"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"clear ref id must be a string", err)
	}
	refRev, err := decodeInt(clearedAny["revision"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"clear ref revision must be an integer", err)
	}
	clearedAt, err := decodeInt64(raw["clearedAt"])
	if err != nil {
		return nil, NewGoalError(GoalErrInconsistent,
			"goal/change clearedAt must be an integer", err)
	}
	return &ClearChangeMeta{
		Kind:      SessionEventType,
		Version:   SessionEventVersion,
		Operation: GoalOpClear,
		Cleared:   GoalRef{ID: GoalId(refID), Revision: refRev},
		ClearedAt: clearedAt,
	}, nil
}

// EncodeSnapshotChange renders the meta as a losslessjson-friendly map
// for sess.Append. Wire shape mirrors the TS payload verbatim.
// Exported so the wire controller can validate-then-append.
func EncodeSnapshotChange(meta *SnapshotChangeMeta) map[string]any {
	return map[string]any{
		"kind":          SessionEventType,
		"version":       SessionEventVersion,
		"operation":     string(meta.Operation),
		"goal":          snapshotToMap(meta.Goal),
		"roundsStarted": meta.RoundsStarted,
		"createdAt":     meta.CreatedAt,
		"updatedAt":     meta.UpdatedAt,
	}
}

// EncodeClearChange renders the clear meta as a losslessjson-friendly
// map for sess.Append. Exported for the wire controller.
func EncodeClearChange(meta *ClearChangeMeta) map[string]any {
	return map[string]any{
		"kind":      SessionEventType,
		"version":   SessionEventVersion,
		"operation": GoalOpClear,
		"cleared":   map[string]any{"id": string(meta.Cleared.ID), "revision": meta.Cleared.Revision},
		"clearedAt": meta.ClearedAt,
	}
}

// snapshotToMap renders a GoalSnapshot as the wire-shape map. The
// BlockedReason is rendered only when present (omitempty behavior).
func snapshotToMap(s GoalSnapshot) map[string]any {
	out := map[string]any{
		"id":            string(s.Ref.ID),
		"revision":      s.Ref.Revision,
		"objective":     s.Objective,
		"phase":         string(s.Phase),
		"maxGoalRounds": s.MaxGoalRounds,
	}
	if s.BlockedReason != nil {
		out["blockedReason"] = map[string]any{
			"code":    s.BlockedReason.Code,
			"message": s.BlockedReason.Message,
		}
	}
	return out
}
