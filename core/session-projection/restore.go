package sessionprojection

// Restore / Hydrate: the cold-read recipe. Given one persisted
// checkpoint and a stored event log suffix, fold every registered
// unit from `Init` (or its persisted row) over the supplied events and
// return the snapshot + refreshed checkpoint. Mirrors dsh
// SessionProjectionRegistry.restore / hydrate.

import (
	"reflect"

	"go-harness/core/session"
)

// RestoreFloor returns the stored-seq a `Restore` tail read over the
// supplied checkpoint must start at: one event BELOW the lowest usable
// watermark (a row is usable when its `Ver` matches the live unit's
// `StateVersion`; an absent or mismatched row pulls the floor to `0`).
// Returns `nil` when no unit is registered (no read needed).
func (r *SessionProjectionRegistry) RestoreFloor(rows ProjectionCheckpoint) *int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var floor *int64
	for _, reg := range r.regs {
		row, ok := rows[reg.def.Key]
		var need int64
		if ok && row.Ver == reg.def.StateVersion {
			need = row.Seq + 1
			if need < 0 {
				need = 0
			}
		} else {
			need = 0
		}
		if floor == nil || need < *floor {
			floor = &need
		}
	}
	if floor == nil {
		return nil
	}
	v := *floor - 1
	if v < 0 {
		v = 0
	}
	return &v
}

// Restore folds every registered unit from `Init` over `events`,
// seeding each from its checkpoint row when usable (matching Ver,
// `seq >= baseSeq - 1`, `seq <= endSeq`). An unusable row with
// `baseSeq > 0` throws (caller should re-read from seq 0 — a crash
// shrank the log below the row's watermark).
//
// `BaseSeq` is the seq `events` starts at (its first event's seq when
// non-empty; 0 for empty).
//
// Returns the snapshot cut at `endSeq` and the refreshed checkpoint
// rows at that cut, ready for a durable write-back.
func (r *SessionProjectionRegistry) Restore(
	rows ProjectionCheckpoint,
	events []session.Event,
	baseSeq int64,
	header session.Header,
) (ProjectionSnapshot, ProjectionCheckpoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	endSeq := baseSeq - 1
	if len(events) > 0 {
		endSeq = events[len(events)-1].Seq
	}
	values := map[string]any{}
	refreshed := ProjectionCheckpoint{}
	for _, reg := range r.regs {
		row, has := rows[reg.def.Key]
		usable := has &&
			row.Ver == reg.def.StateVersion &&
			row.Seq >= baseSeq-1 &&
			row.Seq <= endSeq
		if !usable && baseSeq > 0 {
			return ProjectionSnapshot{}, nil, &restoreError{
				Key:   reg.def.Key,
				Base:  baseSeq,
				Have:  has,
				Ver:   row.Ver,
				Match: reg.def.StateVersion,
			}
		}
		var state any
		var fromSeq int64
		if usable {
			state = row.Val
			fromSeq = row.Seq
		} else {
			state = reg.def.Init(header)
			fromSeq = baseSeq - 1
		}
		startIndex := int(fromSeq - baseSeq + 1)
		if startIndex < 0 {
			startIndex = 0
		}
		for i := startIndex; i < len(events); i++ {
			ev := events[i]
			if ev.Seq != baseSeq+int64(i) {
				return ProjectionSnapshot{}, nil, &restoreError{
					Key: reg.def.Key, Base: baseSeq, Have: has,
					Ver: row.Ver, Match: reg.def.StateVersion,
				}
			}
			state = reg.def.Apply(state, ev)
		}
		if reg.def.View != nil {
			values[reg.def.Key] = reg.def.View(state)
		}
		refreshed[reg.def.Key] = ProjectionCheckpointRow{
			Ver: reg.def.StateVersion,
			Seq: endSeq,
			Val: state,
		}
	}
	return ProjectionSnapshot{AsOfSeq: endSeq, Values: values}, refreshed, nil
}

// Hydrate installs a checkpoint cut on a prepared Session and returns
// the snapshot at that cut. The supplied events are the exact logical
// observation; their seqs start at `baseSeq`. A later publication
// reuses these cells; ordinary live reads and event drive advance any
// constructor-owned suffix exactly once.
func (r *SessionProjectionRegistry) Hydrate(
	sess *session.Session,
	rows ProjectionCheckpoint,
	events []session.Event,
	baseSeq int64,
) (ProjectionSnapshot, error) {
	snap, refreshed, err := r.Restore(rows, events, baseSeq, sess.Header())
	if err != nil {
		return ProjectionSnapshot{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, reg := range r.regs {
		row, ok := refreshed[reg.def.Key]
		if !ok {
			continue
		}
		existing, has := reg.cells[sess]
		if has && existing.observedSeq > row.Seq {
			continue
		}
		reg.cells[sess] = newCell(reg.def, row.Val, row.Seq)
	}
	return snap, nil
}

// restoreError reports a checkpoint that cannot seed a tail read
// (mismatched Ver, missing row, or row past the supplied log end).
type restoreError struct {
	Key   string
	Base  int64
	Have  bool
	Ver   int
	Match int
}

func (e *restoreError) Error() string {
	return "session-projection: cannot restore key " + e.Key +
		" from seq " + itoa(e.Base) +
		" (row present=" + b2s(e.Have) +
		", row.ver=" + itoa64(int64(e.Ver)) +
		", unit.stateVersion=" + itoa64(int64(e.Match)) +
		"); re-read from seq 0"
}

func itoa(n int64) string {
	return itoa64(n)
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func b2s(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// keep reflect import used by tests + future DeepEqual on view values.
var _ = reflect.DeepEqual
