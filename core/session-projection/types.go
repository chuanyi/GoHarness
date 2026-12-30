// Package sessionprojection is the Go port of @deepseek-ai/dsh-session-projection:
// the merge-extensible per-session projection registry. Domain plugins register
// pure synchronous fold units; the framework drives each unit eagerly over every
// committed session event, retains a per-session watermark cache, and serves
// consistent client-visible snapshots (`Snapshot`) plus the change feed
// (`OnChanged`). Persisted checkpoints (`Checkpoint` / `Restore` / `Hydrate`)
// plug into the sibling session-projection-cache package.
//
// One-event-at-a-time discipline: a unit's `Apply` MUST be synchronous and
// MUST return the same state value for events it does not care about — the
// drive uses reference equality (`reflect.ValueOf.Equal`) to skip view
// recomputation. A unit's `View` MUST be synchronous (its result is the
// wire payload).
//
// Go-specific simplifications vs dsh:
//   - No `stateSchema` / `viewSchema` zod validators. Unit authors own type
//     safety; the registry trusts the views and persists them through
//     storage-domain (which has its own per-field type checks).
//   - The registry subscribes to session/created + session/event exactly
//     once at construction; cells materialize lazily on first read or
//     event arrival.
package sessionprojection

import "go-harness/core/session"

// PluginName is the cordis plugin name (dsh: 'session-projection').
const PluginName = "session-projection"

// ServiceName is the cordis service key (dsh ctx.sessionProjections).
const ServiceName = "sessionProjections"

// ProjectionDefinition is one domain's state-driven computation unit: a
// pure synchronous fold plus declarations. The framework drives `Apply`
// on every committed session event; the domain holds no subscriptions
// and owns only the computation. State values MUST be plain JSON-friendly
// (the persisted-cache precondition).
type ProjectionDefinition struct {
	// Key is the unique wire key this unit owns. Two registrations with
	// the same key and matching StateVersion share one unit (ref-counted).
	Key string
	// StateVersion bumps whenever the serialized state fields or fold
	// semantics change, so persisted `(sessionId, key, ver, seq, val)`
	// rows from an older unit are discarded instead of forward-applied
	// into garbage. Non-negative integer.
	StateVersion int
	// Init returns the unit's state for an empty log, given the session's
	// immutable header. The session argument is nil-equivalent to header
	// only at register time.
	Init func(header session.Header) any
	// Apply folds one committed event into the previous state and returns
	// the next state. A unit uninterested in the event MUST return the
	// same value (reference) so the drive can skip view work.
	Apply func(state any, event session.Event) any
	// View projects the unit's state to its client-visible wire payload.
	// Called only when Apply produced a new state reference. The returned
	// value is what `Snapshot` serves and what `OnChanged` emits.
	View func(state any) any
}

// ProjectionSnapshot is one consistent read cut over every registered
// client-visible unit for one session. `AsOfSeq` is the shared watermark
// — the seq of the last event every value reflects (`-1` for an empty log).
type ProjectionSnapshot struct {
	// AsOfSeq is the seq of the last event the values reflect; -1 for an
	// empty log.
	AsOfSeq int64
	// Values is one whole current value per registered key. Missing keys
	// (host-only units) are absent.
	Values map[string]any
}

// ProjectionCheckpointRow is one unit's checkpoint — internal state, the
// seq of the last folded event, and the unit's StateVersion. The
// persisted cache stores one row per registered key per session.
type ProjectionCheckpointRow struct {
	// Ver is the registering unit's StateVersion at fold time.
	Ver int
	// Seq is the seq of the last event folded into Val; -1 for an empty log.
	Seq int64
	// Val is the unit's internal state — plain JSON by the unit contract.
	// The drive stores it as-is (not the live cell reference); consumers
	// may persist it directly.
	Val any
}

// ProjectionCheckpoint is one session's checkpoint rows keyed by
// projection key.
type ProjectionCheckpoint map[string]ProjectionCheckpointRow

// ProjectionChangeListener receives one frame per client-visible unit
// whose raw `View` result changed by reference equality, per committed
// event. `Value` is the schema-validated output; `Seq` is the unit's
// watermark at emission.
type ProjectionChangeListener func(sess *session.Session, key string, value any, seq int64)
