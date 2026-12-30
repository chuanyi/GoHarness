package subagent

// Parent-owned subagent catalog and the child identity / timing projections
// (dsh packages/subagent/subagent/src/catalog.ts + projection.ts).
//
// The 0.1.7 browser discovers children only through these projections: the
// parent header's "N 个子智能体" tree and child navigation read
// `subagentCatalog` on the parent, and a child view reads `subagent`
// (mode — continuable children get a composer, one-shot a read-only record)
// and `subagentTiming` (active duration). Without them no subagent is
// reachable from the UI.

import (
	"encoding/json"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/util/losslessjson"
)

// SubagentCatalogEventType is the parent-owned direct-child discovery event.
const SubagentCatalogEventType = "subagent/catalog"

// SubagentCatalogVersion is the catalog payload version live creation emits.
const SubagentCatalogVersion = 0

// Projection keys served to the browser.
const (
	CatalogProjectionKey  = "subagentCatalog"
	TimingProjectionKey   = "subagentTiming"
	IdentityProjectionKey = "subagent"
)

// catalogEvent is one subagent/catalog payload (dsh SubagentCatalogEvent).
// A continuable entry always carries its label; a one-shot entry may not.
type catalogEvent struct {
	Version        int    `json:"version"`
	ChildID        string `json:"childId"`
	ChildCreatedAt int64  `json:"childCreatedAt"`
	Mode           string `json:"mode"`
	Label          string `json:"label,omitempty"`
}

// EstablishCatalogChild appends a complete direct-child discovery fact to
// its parent Session (dsh establishCatalogChild).
func EstablishCatalogChild(parent *session.Session, child session.Header, mode, label string) {
	if parent == nil {
		return
	}
	ev := catalogEvent{Version: SubagentCatalogVersion, ChildID: child.ID, ChildCreatedAt: child.CreatedAt, Mode: mode, Label: label}
	if mode == DescriptorModeContinuable {
		// A continuable entry must carry a label key (dsh schema).
		parent.Append(SubagentCatalogEventType, map[string]any{
			"version": ev.Version, "childId": ev.ChildID, "childCreatedAt": ev.ChildCreatedAt,
			"mode": ev.Mode, "label": ev.Label,
		})
		return
	}
	parent.Append(SubagentCatalogEventType, ev)
}

// CatalogState is the parent catalog fold state: the entries in catalog
// event order, ignoring facts inherited through a fork seed.
type CatalogState struct {
	InheritedEventCount int              `json:"inheritedEventCount"`
	Entries             []map[string]any `json:"entries,omitempty"`
}

func decodeEventData(ev session.Event, out any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func coerceState[T any](state any) T {
	if s, ok := state.(T); ok {
		return s
	}
	var out T
	if state != nil {
		if raw, err := json.Marshal(state); err == nil {
			_ = json.Unmarshal(raw, &out)
		}
	}
	return out
}

// CatalogProjectionDefinition is the parent-owned direct-child catalog
// projection (dsh subagentCatalogProjectionDefinition). The view is one row
// per child: {id, createdAt, mode, label?}.
func CatalogProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          CatalogProjectionKey,
		StateVersion: 3,
		Init: func(h session.Header) any {
			return CatalogState{InheritedEventCount: h.SeedLength}
		},
		Apply: func(state any, ev session.Event) any {
			if ev.Type != SubagentCatalogEventType {
				return state
			}
			cur := coerceState[CatalogState](state)
			if ev.Seq < int64(cur.InheritedEventCount) {
				return state
			}
			var data catalogEvent
			if !decodeEventData(ev, &data) || data.ChildID == "" {
				return state
			}
			switch data.Mode {
			case DescriptorModeOneShot, DescriptorModeContinuable, "unknown":
			default:
				return state
			}
			row := map[string]any{"id": data.ChildID, "createdAt": data.ChildCreatedAt, "mode": data.Mode}
			if data.Label != "" || data.Mode == DescriptorModeContinuable {
				row["label"] = data.Label
			}
			next := CatalogState{InheritedEventCount: cur.InheritedEventCount}
			next.Entries = append(append([]map[string]any(nil), cur.Entries...), row)
			return next
		},
		View: func(state any) any {
			cur := coerceState[CatalogState](state)
			if cur.Entries == nil {
				return []map[string]any{}
			}
			return cur.Entries
		},
	}
}

// timingState folds turn boundaries around the child's own descriptor (dsh
// TimingState).
type timingState struct {
	SettledMs         int64  `json:"settledMs"`
	ActiveSince       *int64 `json:"activeSince,omitempty"`
	ActiveThrough     int64  `json:"activeThrough,omitempty"`
	PendingTurnStart  *int64 `json:"pendingTurnStart,omitempty"`
	DescriptorSeen    bool   `json:"descriptorSeen"`
	LastTurnCompleted *bool  `json:"lastTurnCompleted,omitempty"`
}

// TimingProjectionDefinition is dsh subagentTimingProjectionDefinition:
// {settledMs, active?: {since, through}, lastTurnCompleted?}.
func TimingProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          TimingProjectionKey,
		StateVersion: 3,
		Init:         func(session.Header) any { return timingState{} },
		Apply: func(state any, ev session.Event) any {
			cur := coerceState[timingState](state)
			t := ev.Time
			switch ev.Type {
			case "turn/start":
				next := cur
				next.LastTurnCompleted = nil
				if cur.DescriptorSeen {
					next.ActiveSince, next.ActiveThrough = &t, t
				} else {
					next.PendingTurnStart = &t
				}
				return next
			case "subagent/descriptor":
				next := timingState{DescriptorSeen: true}
				since := cur.ActiveSince
				if since == nil {
					since = cur.PendingTurnStart
				}
				if since != nil {
					s := *since
					next.ActiveSince, next.ActiveThrough = &s, t
				}
				return next
			case "turn/end":
				if !cur.DescriptorSeen {
					if cur.PendingTurnStart == nil {
						return state
					}
					next := cur
					next.PendingTurnStart = nil
					return next
				}
				if cur.ActiveSince == nil {
					return state
				}
				next := cur
				d := t - *cur.ActiveSince
				if d < 0 {
					d = 0
				}
				next.SettledMs += d
				next.ActiveSince, next.ActiveThrough = nil, 0
				var reason struct {
					Reason struct {
						Kind string `json:"kind"`
					} `json:"reason"`
				}
				decodeEventData(ev, &reason)
				completed := reason.Reason.Kind == "completed"
				next.LastTurnCompleted = &completed
				return next
			}
			if cur.ActiveSince == nil {
				return state
			}
			next := cur
			next.ActiveThrough = t
			return next
		},
		View: func(state any) any {
			cur := coerceState[timingState](state)
			out := map[string]any{"settledMs": cur.SettledMs}
			if cur.ActiveSince != nil {
				out["active"] = map[string]any{"since": *cur.ActiveSince, "through": cur.ActiveThrough}
			}
			if cur.LastTurnCompleted != nil {
				out["lastTurnCompleted"] = *cur.LastTurnCompleted
			}
			return out
		},
	}
}

// identityState is the last valid descriptor identity (dsh IdentityState).
type identityState struct {
	Identity map[string]any `json:"identity,omitempty"`
}

// IdentityProjectionDefinition is dsh subagentIdentityProjectionDefinition:
// the view is {mode, label?, seq} from the last valid subagent/descriptor,
// or null when none (the serializable no-value sentinel).
func IdentityProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          IdentityProjectionKey,
		StateVersion: 2,
		Init:         func(session.Header) any { return identityState{} },
		Apply: func(state any, ev session.Event) any {
			if ev.Type != "subagent/descriptor" {
				return state
			}
			d, ok, err := parseDescriptor(ev.Data)
			if err != nil || !ok {
				return identityState{}
			}
			id := map[string]any{"mode": d.Mode, "seq": ev.Seq}
			if d.Mode == DescriptorModeContinuable || d.Label != "" {
				id["label"] = d.Label
			}
			return identityState{Identity: id}
		},
		View: func(state any) any {
			cur := coerceState[identityState](state)
			if cur.Identity == nil {
				return nil
			}
			return cur.Identity
		},
	}
}
