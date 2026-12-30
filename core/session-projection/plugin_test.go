// Wire + behavior tests for session-projection registry.
package sessionprojection_test

import (
	"sync"
	"sync/atomic"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/util/losslessjson"
)

// mountSessions wires session + session-projection into a fresh cordis
// context. Returns the context, the store (for prepare), and the
// registry service handle.
func mountSessions(t *testing.T) (*cordis.Context, *session.Store, *sessionproj.SessionProjectionRegistry) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	if _, err := ctx.Plugin(sessionproj.Plugin(), nil); err != nil {
		t.Fatalf("mount session-projection: %v", err)
	}
	reg, ok := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	if !ok {
		t.Fatal("registry not provided")
	}
	return ctx, store, reg
}

// counterUnit is a minimal client-visible projection: counts every
// event in `Init` order, exposes the running total via `View`.
func counterUnit() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "counter",
		StateVersion: 1,
		Init: func(_ session.Header) any {
			return uint64(0)
		},
		Apply: func(state any, _ session.Event) any {
			return state.(uint64) + 1
		},
		View: func(state any) any {
			return state.(uint64)
		},
	}
}

// hostOnlyUnit is a unit with no `View` — present in Checkpoint but
// absent from Snapshot.
func hostOnlyUnit() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "hostOnly",
		StateVersion: 1,
		Init:         func(_ session.Header) any { return "seed" },
		Apply:        func(state any, _ session.Event) any { return state },
	}
}

// TestServiceNamePinned pins the cordis service key + plugin name.
func TestServiceNamePinned(t *testing.T) {
	if sessionproj.ServiceName != "sessionProjections" {
		t.Fatalf("ServiceName drift: %q", sessionproj.ServiceName)
	}
	if sessionproj.PluginName != "session-projection" {
		t.Fatalf("PluginName drift: %q", sessionproj.PluginName)
	}
}

// TestRegisterAndSnapshot verifies Register + Snapshot over an event
// firehose (eager drive).
func TestRegisterAndSnapshot(t *testing.T) {
	_, store, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 5; i++ {
		sess.Append("user/message", map[string]any{"text": "hi"})
	}
	snap := reg.Snapshot(sess, nil)
	if snap.AsOfSeq != 4 {
		t.Errorf("AsOfSeq: want 4, got %d", snap.AsOfSeq)
	}
	v, ok := snap.Values["counter"].(uint64)
	if !ok {
		t.Fatalf("counter view missing or wrong type: %T", snap.Values["counter"])
	}
	if v != 5 {
		t.Errorf("counter view: want 5, got %d", v)
	}
}

// TestSnapshotFiltersByKeys verifies the `keys` selector.
func TestSnapshotFiltersByKeys(t *testing.T) {
	_, store, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "hi"})
	snap := reg.Snapshot(sess, []string{"counter"})
	if len(snap.Values) != 1 {
		t.Errorf("filtered snapshot keys: want 1, got %d", len(snap.Values))
	}
	snap = reg.Snapshot(sess, []string{"absent"})
	if len(snap.Values) != 0 {
		t.Errorf("absent filter should yield empty values, got %d", len(snap.Values))
	}
}

// TestHostOnlyUnitExcludedFromSnapshot verifies that units without
// `View` are checkpointed but absent from client-visible snapshots.
func TestHostOnlyUnitExcludedFromSnapshot(t *testing.T) {
	_, store, reg := mountSessions(t)
	if _, err := reg.Register(hostOnlyUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "hi"})
	snap := reg.Snapshot(sess, nil)
	if _, present := snap.Values["hostOnly"]; present {
		t.Error("host-only unit must not appear in Snapshot")
	}
	if got := reg.StateOf(sess, "hostOnly"); got != "seed" {
		t.Errorf("StateOf: want %q, got %v", "seed", got)
	}
}

// TestReferenceEqualityNoRecompute verifies that Apply returning the
// same state reference skips View recomputation.
func TestReferenceEqualityNoRecompute(t *testing.T) {
	_, store, reg := mountSessions(t)
	// Stable state — never changes.
	stableDef := sessionproj.ProjectionDefinition{
		Key:          "stable",
		StateVersion: 1,
		Init:         func(_ session.Header) any { return "fixed" },
		Apply:        func(state any, _ session.Event) any { return state },
		View:         func(state any) any { return state },
	}
	if _, err := reg.Register(stableDef); err != nil {
		t.Fatalf("Register: %v", err)
	}
	var notifyCount atomic.Int32
	reg.OnChanged(func(_ *session.Session, key string, _ any, _ int64) {
		if key == "stable" {
			notifyCount.Add(1)
		}
	})
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 5; i++ {
		sess.Append("user/message", map[string]any{"text": "hi"})
	}
	if n := notifyCount.Load(); n != 0 {
		t.Errorf("stable unit should never notify; got %d", n)
	}
	snap := reg.Snapshot(sess, nil)
	if snap.Values["stable"] != "fixed" {
		t.Errorf("stable view: want %q, got %v", "fixed", snap.Values["stable"])
	}
}

// TestOnChangedFiresOnViewMutation verifies the change feed fires only
// when the View result changes by reference equality.
func TestOnChangedFiresOnViewMutation(t *testing.T) {
	_, store, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	var gotSeq int64
	var mu sync.Mutex
	reg.OnChanged(func(sess *session.Session, key string, value any, seq int64) {
		mu.Lock()
		defer mu.Unlock()
		gotSeq = seq
	})
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "a"})
	sess.Append("user/message", map[string]any{"text": "b"})
	mu.Lock()
	defer mu.Unlock()
	if gotSeq != 1 {
		t.Errorf("expected last notify seq=1, got %d", gotSeq)
	}
}

// TestOnChangedFiresWhenViewTransitionsToNil is the regression test
// for the "/goal clear leaves UI stuck" bug. The goal projection's
// View returns nil when Current is nil (after a clear event); the
// drive used to reset cell.currView to nil before the comparison
// and then compare the freshly-computed nil view against nil, so
// the change→nil transition looked like a no-op and listeners
// never got the "no goal anymore" signal. The same shape affected
// todos on turn/start (state becomes nil) and any other unit whose
// View returns nil for the terminal state.
func TestOnChangedFiresWhenViewTransitionsToNil(t *testing.T) {
	_, store, reg := mountSessions(t)
	// minimal unit mirroring the goal shape: View returns the
	// state, or nil when the state is nil.
	def := sessionproj.ProjectionDefinition{
		Key:          "nullable",
		StateVersion: 1,
		Init:         func(_ session.Header) any { return "idle" },
		Apply: func(state any, ev session.Event) any {
			if ev.Type == "clear" {
				return nil
			}
			// "set" forces a real state change so the first
			// drive pass observes a view transition (idle→live).
			return "live"
		},
		View: func(state any) any {
			if state == nil {
				return nil
			}
			return state
		},
	}
	if _, err := reg.Register(def); err != nil {
		t.Fatalf("Register: %v", err)
	}
	var gotValue any
	var gotSeq int64
	var fired int
	var mu sync.Mutex
	reg.OnChanged(func(_ *session.Session, key string, value any, seq int64) {
		if key != "nullable" {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fired++
		gotValue = value
		gotSeq = seq
	})
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("set", map[string]any{})   // state becomes "live" → notify
	sess.Append("clear", map[string]any{}) // state becomes nil → notify
	mu.Lock()
	defer mu.Unlock()
	if fired != 2 {
		t.Fatalf("OnChanged fired %d times, want 2 (set + clear)", fired)
	}
	if gotValue != nil {
		t.Errorf("after clear: last notify value = %v, want nil", gotValue)
	}
	if gotSeq != 1 {
		t.Errorf("after clear: last notify seq = %d, want 1", gotSeq)
	}
}

// TestRegisterRejectsEmptyKey verifies validation.
func TestRegisterRejectsEmptyKey(t *testing.T) {
	_, _, reg := mountSessions(t)
	_, err := reg.Register(sessionproj.ProjectionDefinition{Key: ""})
	if err == nil {
		t.Fatal("empty key must reject")
	}
}

// TestRegisterVersionMismatchOnSameKey verifies loud failure on
// conflicting StateVersion for the same key.
func TestRegisterVersionMismatchOnSameKey(t *testing.T) {
	_, _, reg := mountSessions(t)
	def := counterUnit()
	if _, err := reg.Register(def); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	def2 := def
	def2.StateVersion = 2
	if _, err := reg.Register(def2); err == nil {
		t.Fatal("version mismatch must reject")
	}
}

// TestUnregisterRemovesUnit verifies ref-counting semantics: two
// registers, one unregister keeps the unit; second unregister drops.
func TestUnregisterRemovesUnit(t *testing.T) {
	_, store, reg := mountSessions(t)
	def := counterUnit()
	dispose1, err := reg.Register(def)
	if err != nil {
		t.Fatalf("Register #1: %v", err)
	}
	dispose2, err := reg.Register(def)
	if err != nil {
		t.Fatalf("Register #2: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "a"})
	snap := reg.Snapshot(sess, nil)
	if snap.Values["counter"].(uint64) != 1 {
		t.Fatalf("counter after 1 register-keep: want 1, got %v", snap.Values["counter"])
	}
	dispose1()
	snap = reg.Snapshot(sess, nil)
	if _, ok := snap.Values["counter"]; !ok {
		t.Fatal("counter should still be present after first unregister")
	}
	dispose2()
	snap = reg.Snapshot(sess, nil)
	if _, ok := snap.Values["counter"]; ok {
		t.Fatal("counter should be gone after last unregister")
	}
}

// TestCheckpointAndRestore verifies the cold-read recipe: build a
// checkpoint + replay through Restore; values match Snapshot at the
// same cut.
func TestCheckpointAndRestore(t *testing.T) {
	_, store, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 3; i++ {
		sess.Append("user/message", map[string]any{"text": "hi"})
	}
	checkpoint := reg.Checkpoint(sess)
	if checkpoint["counter"].Seq != 2 {
		t.Errorf("checkpoint seq: want 2, got %d", checkpoint["counter"].Seq)
	}
	events := sess.Events()
	snap, _, err := reg.Restore(checkpoint, events, 0, sess.Header())
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if snap.Values["counter"].(uint64) != 3 {
		t.Errorf("Restore counter: want 3, got %v", snap.Values["counter"])
	}
}

// TestRestoreFloorComputesCorrectAnchor.
func TestRestoreFloorComputesCorrectAnchor(t *testing.T) {
	_, _, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	rows := sessionproj.ProjectionCheckpoint{
		"counter": {Ver: 1, Seq: 4, Val: uint64(5)},
	}
	floor := reg.RestoreFloor(rows)
	if floor == nil || *floor != 4 {
		t.Errorf("RestoreFloor: want 4, got %v", floor)
	}
}

// TestRestoreFloorOnMissingRow returns 0.
func TestRestoreFloorOnMissingRow(t *testing.T) {
	_, _, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	floor := reg.RestoreFloor(sessionproj.ProjectionCheckpoint{})
	if floor == nil || *floor != 0 {
		t.Errorf("RestoreFloor on empty: want 0, got %v", floor)
	}
}

// TestRestoreOnVersionMismatchFails.
func TestRestoreOnVersionMismatchFails(t *testing.T) {
	_, _, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	rows := sessionproj.ProjectionCheckpoint{
		"counter": {Ver: 99, Seq: 0, Val: uint64(0)},
	}
	_, _, err := reg.Restore(rows, nil, 5, session.Header{ID: "x"})
	if err == nil {
		t.Fatal("version mismatch with non-zero base must fail")
	}
}

// TestCachedSnapshotHints verifies zero-I/O cached read.
func TestCachedSnapshotHints(t *testing.T) {
	_, store, reg := mountSessions(t)
	sess := store.Prepare("s1", session.PrepareOptions{})
	// No register yet → no cells → CachedSnapshot returns nil.
	if snap := reg.CachedSnapshot(sess, nil); snap != nil {
		t.Fatalf("CachedSnapshot before register: want nil, got %+v", snap)
	}
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	// Register seeded a cell from sess.Events() (empty).
	snap := reg.CachedSnapshot(sess, nil)
	if snap == nil {
		t.Fatal("CachedSnapshot after register: want non-nil")
	}
	if snap.AsOfSeq != -1 {
		t.Errorf("cached AsOfSeq for empty: want -1, got %d", snap.AsOfSeq)
	}
}

// TestViewCheckpointSkipsVersionMismatch verifies stale rows are
// dropped.
func TestViewCheckpointSkipsVersionMismatch(t *testing.T) {
	_, _, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	rows := sessionproj.ProjectionCheckpoint{
		"counter": {Ver: 99, Seq: 0, Val: uint64(0)},
	}
	out := reg.ViewCheckpoint(rows, nil)
	if _, present := out["counter"]; present {
		t.Error("stale row must be absent from ViewCheckpoint")
	}
}

// TestHydrateInstallsCells ensures Hydrate seeds the registry's
// per-session cells at the supplied cut.
func TestHydrateInstallsCells(t *testing.T) {
	_, store, reg := mountSessions(t)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	// Build events + checkpoint by hand.
	events := []session.Event{
		{Seq: 0, Type: "user/message", Data: losslessjson.MustUnmarshal([]byte(`{"text":"x"}`))},
		{Seq: 1, Type: "user/message", Data: losslessjson.MustUnmarshal([]byte(`{"text":"y"}`))},
	}
	sess := store.Prepare("hydrated", session.PrepareOptions{})
	header := sess.Header()
	snap, err := reg.Hydrate(sess, sessionproj.ProjectionCheckpoint{}, events, 0)
	if err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	if snap.AsOfSeq != 1 {
		t.Errorf("Hydrate AsOfSeq: want 1, got %d", snap.AsOfSeq)
	}
	// After Hydrate, Snapshot must reflect the seeded cut without
	// folding the empty in-memory log again.
	snap2 := reg.Snapshot(sess, nil)
	if snap2.Values["counter"].(uint64) != 2 {
		t.Errorf("post-Hydrate counter: want 2, got %v", snap2.Values["counter"])
	}
	_ = header
}
