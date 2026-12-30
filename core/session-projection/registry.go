package sessionprojection

// SessionProjectionRegistry: the projection unit table and its drive
// (dsh SessionProjectionRegistry). Subscribes to session/created +
// session/event; every committed event passes every registered unit's
// Apply (eager drive). A changed state computes the next
// client view; the change feed is notified only when its raw result
// changes under reflect.DeepEqual.
//
// Cells build lazily — a unit registered after events flowed, or a
// session older than the registry, folds `Init` over the in-memory log
// on first touch.
//
// Registration is an effect (disposer rides the calling fiber). One key
// may be registered multiple times (ref-counted) so domains can mount
// their units conditionally without unregister-then-re-register dances.

import (
	"fmt"
	"reflect"
	"sort"
	"sync"

	"gocordis/cordis"

	"go-harness/core/session"
)

// unitCell is one unit's per-session watermark and live-drive view buffer.
type unitCell struct {
	state       any
	observedSeq int64
	currView    any
}

// registration is one unit definition plus its per-session cells (the
// cells are dropped whole once the last registrant releases the unit).
type registration struct {
	def   ProjectionDefinition
	cells map[*session.Session]*unitCell
	refs  int
}

// SessionProjectionRegistry is the ctx service (dsh ctx.sessionProjections).
type SessionProjectionRegistry struct {
	ctx         *cordis.Context
	store       *session.Store
	mu          sync.Mutex
	regs        map[string]*registration
	listenerSeq uint64
	listeners   map[uint64]ProjectionChangeListener
	delivery    map[*session.Session][]deliveryBatch
}

// newRegistry builds the registry, subscribes to session/created +
// session/event, and returns it. Caller provides ctx + sessions.
func newRegistry(ctx *cordis.Context, store *session.Store) *SessionProjectionRegistry {
	r := &SessionProjectionRegistry{
		ctx:       ctx,
		store:     store,
		regs:      map[string]*registration{},
		listeners: map[uint64]ProjectionChangeListener{},
	}
	if _, err := cordis.On(ctx, session.SessionCreated, r.onSessionCreated); err != nil {
		// Plugin construction failure: signal via Apply. This code path
		// is unreachable in practice because Apply is the only caller.
		panic(fmt.Sprintf("session-projection: subscribe session/created: %v", err))
	}
	if _, err := cordis.On(ctx, session.SessionEvent, r.onSessionEvent); err != nil {
		panic(fmt.Sprintf("session-projection: subscribe session/event: %v", err))
	}
	return r
}

// onSessionCreated pre-builds cells for any unit already registered at the
// moment a session is created. Units registered AFTER creation lazily
// build on first read or event.
func (r *SessionProjectionRegistry) onSessionCreated(p session.CreatedPayload) {
	sess := p.Session
	if sess == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, reg := range r.regs {
		if _, exists := reg.cells[sess]; exists {
			continue
		}
		reg.cells[sess] = r.buildCell(reg.def, sess.Header(), sess.Events())
	}
}

// onSessionEvent drives every registered unit through one event.
func (r *SessionProjectionRegistry) onSessionEvent(p session.EventPayload) {
	sess, ok := r.store.Get(p.SessionID)
	if !ok {
		// Event arrived for a session we don't know — should not happen
		// because session.Append fires session/event only after the event
		// lands in the live session.
		return
	}
	r.drive(sess, p.Event)
}

// Register installs one domain's unit. The returned disposer unregisters
// it; called automatically on fiber unload if registered through an effect.
// A unit with the same Key + StateVersion as an existing registration
// shares the unit (ref-counted); a version mismatch on the same key
// fails loudly.
func (r *SessionProjectionRegistry) Register(def ProjectionDefinition) (func(), error) {
	if def.Key == "" {
		return nil, fmt.Errorf("session-projection: unit key must be non-empty")
	}
	if def.Init == nil || def.Apply == nil {
		return nil, fmt.Errorf("session-projection: unit %q missing Init or Apply", def.Key)
	}
	if def.StateVersion < 0 {
		return nil, fmt.Errorf("session-projection: unit %q StateVersion must be non-negative, got %d", def.Key, def.StateVersion)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.regs[def.Key]; ok {
		if existing.def.StateVersion != def.StateVersion {
			return nil, fmt.Errorf(
				"session-projection: key %q already registered at stateVersion %d; refusing to share with stateVersion %d",
				def.Key, existing.def.StateVersion, def.StateVersion,
			)
		}
		existing.refs++
		key := def.Key
		return func() { r.unregister(key) }, nil
	}
	reg := &registration{
		def:   def,
		cells: map[*session.Session]*unitCell{},
		refs:  1,
	}
	// Seed cells for every live session (so a unit added mid-stream
	// doesn't trail — the next event will fold its full log into Init).
	for _, sess := range r.store.List() {
		reg.cells[sess] = r.buildCell(def, sess.Header(), sess.Events())
	}
	r.regs[def.Key] = reg
	key := def.Key
	return func() { r.unregister(key) }, nil
}

// unregister drops one ref. The last ref removes the unit entirely.
func (r *SessionProjectionRegistry) unregister(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	reg, ok := r.regs[key]
	if !ok {
		return
	}
	reg.refs--
	if reg.refs > 0 {
		return
	}
	delete(r.regs, key)
}

// OnChanged subscribes to the change feed. The returned disposer removes
// the listener. Callbacks run outside the lock in session order.
// Concurrent or nested drives enqueue behind the active dispatcher.
func (r *SessionProjectionRegistry) OnChanged(listener ProjectionChangeListener) func() {
	r.mu.Lock()
	r.listenerSeq++
	id := r.listenerSeq
	r.listeners[id] = listener
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.listeners, id)
	}
}

// StateOf returns a unit's host state at the session cursor, or nil for
// an unregistered key. A read never advances the live delivery cursor.
func (r *SessionProjectionRegistry) StateOf(sess *session.Session, key string) any {
	r.mu.Lock()
	defer r.mu.Unlock()
	reg, ok := r.regs[key]
	if !ok {
		return nil
	}
	return r.cellForLocked(reg, sess, sess.Events()).state
}

// Snapshot returns one consistent cut over every registered unit for
// one session. Values are schema-trusted (no viewSchema). `AsOfSeq` is
// the seq of the last event all values reflect (-1 for empty log).
func (r *SessionProjectionRegistry) Snapshot(sess *session.Session, keys []string) ProjectionSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := sess.Events()
	values := map[string]any{}
	selected := keySet(keys)
	for _, reg := range r.regs {
		if reg.def.View == nil {
			continue // host-only unit
		}
		if selected != nil && !selected[reg.def.Key] {
			continue
		}
		cell := r.cellForLocked(reg, sess, events)
		if cell == nil {
			continue
		}
		values[reg.def.Key] = reg.def.View(cell.state)
	}
	return ProjectionSnapshot{AsOfSeq: seqOf(events), Values: values}
}

// CachedSnapshot returns one cut using already-materialized cells
// without folding history. Values may trail the live session and are
// therefore hints, not a complete baseline. Returns nil if no cell
// exists.
func (r *SessionProjectionRegistry) CachedSnapshot(sess *session.Session, keys []string) *ProjectionSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	values := map[string]any{}
	selected := keySet(keys)
	var asOf int64 = -1
	hasAny := false
	for _, reg := range r.regs {
		if reg.def.View == nil {
			continue
		}
		if selected != nil && !selected[reg.def.Key] {
			continue
		}
		cell, ok := reg.cells[sess]
		if !ok {
			continue
		}
		values[reg.def.Key] = reg.def.View(cell.state)
		if !hasAny {
			asOf = cell.observedSeq
			hasAny = true
		} else if cell.observedSeq < asOf {
			asOf = cell.observedSeq
		}
	}
	if !hasAny {
		return nil
	}
	return &ProjectionSnapshot{AsOfSeq: asOf, Values: values}
}

// Checkpoint returns one `(key → {ver, seq, val})` row per registered
// unit for one session. The returned `val` is the live cell reference
// — callers MUST NOT mutate it. Use `CloneCheckpoint` for a detached
// copy suitable for persistence.
func (r *SessionProjectionRegistry) Checkpoint(sess *session.Session) ProjectionCheckpoint {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := sess.Events()
	out := ProjectionCheckpoint{}
	for _, reg := range r.regs {
		cell := r.cellForLocked(reg, sess, events)
		out[reg.def.Key] = ProjectionCheckpointRow{
			Ver: reg.def.StateVersion,
			Seq: cell.observedSeq,
			Val: cell.state,
		}
	}
	return out
}

// ViewCheckpoint applies `View` to each row whose StateVersion matches
// the live unit. Mismatched or absent rows leave their key absent. This
// is the zero-I/O rung of the read ladder: values are as stale as the
// rows but never wrong (assuming the unit's `View` is total).
func (r *SessionProjectionRegistry) ViewCheckpoint(rows ProjectionCheckpoint, keys []string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	values := map[string]any{}
	selected := keySet(keys)
	for _, reg := range r.regs {
		if reg.def.View == nil {
			continue
		}
		if selected != nil && !selected[reg.def.Key] {
			continue
		}
		row, ok := rows[reg.def.Key]
		if !ok || row.Ver != reg.def.StateVersion {
			continue
		}
		values[reg.def.Key] = reg.def.View(row.Val)
	}
	return values
}

type projectionChange struct {
	key   string
	value any
	seq   int64
}

type deliveryBatch struct {
	changes   []projectionChange
	listeners []ProjectionChangeListener
}

// Replay the missing suffix through the same change detector, including nil clears.
func (r *SessionProjectionRegistry) drive(sess *session.Session, event session.Event) {
	r.mu.Lock()
	var batch deliveryBatch
	var events []session.Event
	for _, reg := range r.regs {
		cell := reg.cells[sess]
		if cell == nil {
			cell = r.buildCell(reg.def, sess.Header(), nil)
			reg.cells[sess] = cell
		}
		if cell.observedSeq >= event.Seq {
			continue
		}
		if cell.observedSeq+1 < event.Seq {
			if events == nil {
				events = sess.Events()
			}
			if event.Seq >= int64(len(events)) {
				continue
			}
			for _, ev := range events[cell.observedSeq+1 : event.Seq] {
				batch.apply(reg.def, cell, ev)
			}
		}
		batch.apply(reg.def, cell, event)
	}
	if len(batch.changes) == 0 || len(r.listeners) == 0 {
		r.mu.Unlock()
		return
	}
	// A gap can change multiple units. Preserve event order across keys.
	if events != nil {
		sort.SliceStable(batch.changes, func(i, j int) bool { return batch.changes[i].seq < batch.changes[j].seq })
	}
	for _, l := range r.listeners {
		batch.listeners = append(batch.listeners, l)
	}
	// A single drainer per session prevents a slower callback from
	// overwriting a newer full view. Never wait for a reentrant listener.
	if r.delivery == nil {
		r.delivery = make(map[*session.Session][]deliveryBatch)
	}
	if q, busy := r.delivery[sess]; busy {
		r.delivery[sess] = append(q, batch)
		r.mu.Unlock()
		return
	}
	r.delivery[sess] = nil
	// Do not strand this session if a listener unwinds into the host.
	drained := false
	defer func() {
		if !drained {
			r.mu.Lock()
			delete(r.delivery, sess)
			r.mu.Unlock()
		}
	}()
	for {
		r.mu.Unlock()
		for _, n := range batch.changes {
			for _, l := range batch.listeners {
				l(sess, n.key, n.value, n.seq)
			}
		}
		r.mu.Lock()
		q := r.delivery[sess]
		if len(q) == 0 {
			drained = true
			delete(r.delivery, sess)
			r.mu.Unlock()
			return
		}
		batch = q[0]
		q[0] = deliveryBatch{}
		r.delivery[sess] = q[1:]
	}
}

func (b *deliveryBatch) apply(def ProjectionDefinition, cell *unitCell, ev session.Event) {
	prev := cell.state
	cell.state = def.Apply(prev, ev)
	cell.observedSeq = ev.Seq
	if def.View == nil || reflect.DeepEqual(prev, cell.state) {
		return
	}
	view := def.View(cell.state)
	if !reflect.DeepEqual(view, cell.currView) {
		b.changes = append(b.changes, projectionChange{def.Key, view, ev.Seq})
	}
	cell.currView = view
}

// buildCell folds `events` from Init into a fresh cell watermarked at
// the last folded event (or -1 for empty).
func (r *SessionProjectionRegistry) buildCell(def ProjectionDefinition, header session.Header, events []session.Event) *unitCell {
	state := def.Init(header)
	var observed int64 = -1
	for _, ev := range events {
		state = def.Apply(state, ev)
		observed = ev.Seq
	}
	return newCell(def, state, observed)
}

func newCell(def ProjectionDefinition, state any, observed int64) *unitCell {
	cell := &unitCell{state: state, observedSeq: observed}
	if def.View != nil {
		cell.currView = def.View(state)
	}
	return cell
}

// Reads may race ahead of SessionEvent. Fold the immutable state on a
// private copy so a read cannot acknowledge an undelivered transition.
func (r *SessionProjectionRegistry) cellForLocked(reg *registration, sess *session.Session, events []session.Event) *unitCell {
	live := reg.cells[sess]
	if live == nil {
		live = r.buildCell(reg.def, sess.Header(), nil)
		reg.cells[sess] = live
	}
	if live.observedSeq >= seqOf(events) {
		return live
	}
	cut := *live
	for _, ev := range events[cut.observedSeq+1:] {
		cut.state = reg.def.Apply(cut.state, ev)
		cut.observedSeq = ev.Seq
	}
	return &cut
}

func seqOf(events []session.Event) int64 {
	if len(events) == 0 {
		return -1
	}
	return events[len(events)-1].Seq
}

// keySet builds a `set` of selected keys. A nil receiver means "all keys".
func keySet(keys []string) map[string]bool {
	if keys == nil {
		return nil
	}
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out
}
