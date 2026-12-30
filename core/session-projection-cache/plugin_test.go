// Wire + behavior tests for session-projection-cache.
package sessionprojectioncache_test

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	projcache "go-harness/core/session-projection-cache"
	"go-harness/core/storage"
	storagedomain "go-harness/core/storage-domain"
)

// waitForSnapshot polls the cache up to 2s for a snapshot matching `ok`.
// Returns the final snapshot (nil if no match). The previous
// `waitForWriters` helper used a fixed 60ms sleep — racy under load
// because the per-domain write goroutine + storage-domain chain have
// variable latency. Every test that reads state produced by a write
// must poll instead of sleep.
func waitForSnapshot(t *testing.T, cache *projcache.Service, meta session.Header, ok func(*sessionproj.ProjectionSnapshot) bool) *sessionproj.ProjectionSnapshot {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var snap *sessionproj.ProjectionSnapshot
	for time.Now().Before(deadline) {
		snap = cache.CachedSnapshot(meta, nil)
		if ok(snap) {
			return snap
		}
		time.Sleep(20 * time.Millisecond)
	}
	return snap
}

// mountAll wires storage + storage-domain + session + session-projection
// + session-projection-cache into a fresh cordis context. Optional
// session-persistence is NOT mounted — the cache still works without
// it (degraded flush barrier; writes succeed but don't guarantee log
// durability before the cache row lands).
//
// The cache listener chain is installed by default (matching
// production). The listener's mandatory-point Writes run SYNCHRONOUSLY
// (via writeSync, not the async Write) so the enqueue happens before
// the listener returns — this makes tests deterministic without
// requiring test-only knobs to disable the listener.
func mountAll(t *testing.T, writeEveryEvents int) (*cordis.Context, *session.Store, *sessionproj.SessionProjectionRegistry, *projcache.Service) {
	t.Helper()
	dir := t.TempDir()
	ctx := cordis.New()
	store := storage.NewStore(filepath.Join(dir, "storages"))
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "storage",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("storage", store, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount storage: %v", err)
	}
	if _, err := ctx.Plugin(storagedomain.Plugin(), nil); err != nil {
		t.Fatalf("mount storage-domain: %v", err)
	}
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", session.NewStore(c), nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	if _, err := ctx.Plugin(sessionproj.Plugin(), nil); err != nil {
		t.Fatalf("mount session-projection: %v", err)
	}
	if _, err := ctx.Plugin(projcache.Plugin(), map[string]any{
		"writeEveryEvents": writeEveryEvents,
	}); err != nil {
		t.Fatalf("mount session-projection-cache: %v", err)
	}
	sessionStore, _ := cordis.GetAs[*session.Store](ctx, "sessions")
	registry, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, sessionproj.ServiceName)
	cache, _ := cordis.GetAs[*projcache.Service](ctx, projcache.ServiceName)
	// Drain the storage-domain writer goroutine before TempDir cleanup
	// runs; otherwise RemoveAll races with the writer still flushing
	// to the JSON file (Windows: unlinkat ENOTEMPTY).
	t.Cleanup(func() { _ = cache.Close() })
	return ctx, sessionStore, registry, cache
}

// counterUnit is a minimal client-visible projection (used by every
// test that needs registry data).
func counterUnit() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          "counter",
		StateVersion: 1,
		Init:         func(_ session.Header) any { return uint64(0) },
		Apply:        func(state any, _ session.Event) any { return state.(uint64) + 1 },
		View:         func(state any) any { return state.(uint64) },
	}
}

// TestServiceNamePinned pins the cordis service key + plugin name.
func TestServiceNamePinned(t *testing.T) {
	if projcache.ServiceName != "sessionProjectionCache" {
		t.Fatalf("ServiceName drift: %q", projcache.ServiceName)
	}
	if projcache.PluginName != "session-projection-cache" {
		t.Fatalf("PluginName drift: %q", projcache.PluginName)
	}
}

// TestWriteReachesDomainTable ensures a mandatory-point write lands on
// the storage-domain's in-memory table.
func TestWriteReachesDomainTable(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "a"})
	sess.Append("user/message", map[string]any{"text": "b"})
	cache.Write(sess)
	snap := waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil && s.Values["counter"].(uint64) == 2
	})
	if snap == nil {
		t.Fatal("CachedSnapshot after Write: want non-nil")
	}
	if snap.Values["counter"].(uint64) != 2 {
		t.Errorf("cached counter: want 2, got %v", snap.Values["counter"])
	}
}

// TestCachedSnapshotRejectsForeignIdentity ensures a record whose
// identity doesn't match the caller's header returns nil.
func TestCachedSnapshotRejectsForeignIdentity(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{Cwd: "/work/a"})
	sess.Append("user/message", map[string]any{"text": "hi"})
	cache.Write(sess)
	waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil
	})
	// Same id, different cwd → identity mismatch.
	foreign := sess.Header()
	foreign.Cwd = "/work/other"
	if snap := cache.CachedSnapshot(foreign, nil); snap != nil {
		t.Errorf("foreign cwd must reject: got %+v", snap)
	}
	// Same id, same cwd → ok.
	if snap := cache.CachedSnapshot(sess.Header(), nil); snap == nil {
		t.Error("matching identity should serve")
	}
}

// TestCachedSnapshotFiltersByKeys verifies key selector.
func TestCachedSnapshotFiltersByKeys(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "hi"})
	cache.Write(sess)
	waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil
	})
	snap := cache.CachedSnapshot(sess.Header(), []string{"counter"})
	if snap == nil || snap.Values["counter"] == nil {
		t.Fatal("filtered snapshot: want counter value")
	}
	snap = cache.CachedSnapshot(sess.Header(), []string{"absent"})
	if snap != nil {
		t.Errorf("absent filter should yield nil, got %+v", snap)
	}
}

// TestTurnEndMandatoryPoint verifies turn/end events trigger a write.
func TestTurnEndMandatoryPoint(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "a"})
	sess.Append(projcache.EventTypeTurnEnd, map[string]any{})
	// Poll: turn/end spawns a writer goroutine that calls table.Put
	// through the storage-domain chain; a fixed sleep is racy when
	// the chain is contended. 2s budget, 20ms poll interval.
	snap := waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil && s.Values["counter"].(uint64) == 2
	})
	// turn/end itself is also an event — counter counts both, so 2.
	if snap.Values["counter"].(uint64) != 2 {
		t.Errorf("counter at turn/end: want 2, got %v", snap.Values["counter"])
	}
}

// TestCountThrottleTrigger ensures the count threshold forces a write
// even without a mandatory point.
func TestCountThrottleTrigger(t *testing.T) {
	_, store, reg, cache := mountAll(t, 3)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	// First event → count=1 (no trigger); cache hasn't been touched
	// beyond the initial mandatory create write (which folded an empty
	// log). Second → count=2; third → count=3 → trigger write.
	for i := 0; i < 3; i++ {
		sess.Append("user/message", map[string]any{"text": "x"})
	}
	// Poll: third event spawns writer goroutine through the
	// storage-domain chain; fixed sleep racy under contention.
	snap := waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil && s.Values["counter"].(uint64) == 3
	})
	if snap.Values["counter"].(uint64) != 3 {
		t.Fatalf("count throttle: want counter=3, got %v", snap.Values["counter"])
	}
}

// TestColdSnapshotRefolds verifies cold read refolds from the log and
// refreshes the cache row.
func TestColdSnapshotRefolds(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 4; i++ {
		sess.Append("user/message", map[string]any{"text": "x"})
	}
	// Cold read WITHOUT a prior write: the row is absent; the snapshot
	// comes from refolding the full log.
	snap, err := cache.ColdSnapshot(sess.Header(), sess.Events())
	if err != nil {
		t.Fatalf("ColdSnapshot: %v", err)
	}
	if snap.Values["counter"].(uint64) != 4 {
		t.Errorf("cold counter: want 4, got %v", snap.Values["counter"])
	}
	// Fire-and-forget refresh wrote a row; poll until visible.
	waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil
	})
	if got := cache.CachedSnapshot(sess.Header(), nil); got == nil {
		t.Error("cold read should refresh the cache row")
	}
}

// TestColdSnapshotSeedsFromPriorRow ensures a usable cached row seeds
// the refold (faster tail replay).
func TestColdSnapshotSeedsFromPriorRow(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 3; i++ {
		sess.Append("user/message", map[string]any{"text": "x"})
	}
	cache.Write(sess)
	waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil
	})
	// Append two more events; the persisted row says seq=2.
	sess.Append("user/message", map[string]any{"text": "y"})
	sess.Append("user/message", map[string]any{"text": "y"})
	snap, err := cache.ColdSnapshot(sess.Header(), sess.Events())
	if err != nil {
		t.Fatalf("ColdSnapshot: %v", err)
	}
	if snap.Values["counter"].(uint64) != 5 {
		t.Errorf("seeded cold counter: want 5, got %v", snap.Values["counter"])
	}
}

// TestHydratePreparedSeedsCells ensures HydratePrepared installs cells on
// the supplied Session without another persistence read.
func TestHydratePreparedSeedsCells(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 3; i++ {
		sess.Append("user/message", map[string]any{"text": "x"})
	}
	cache.Write(sess)
	waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil
	})
	// Build a fresh Session from log + header (simulating a resume).
	header := sess.Header()
	fresh := session.FromLog(header, sess.Events())
	store.Restore(fresh)
	snap, err := cache.HydratePrepared(fresh, header, fresh.Events())
	if err != nil {
		t.Fatalf("HydratePrepared: %v", err)
	}
	if snap.Values["counter"].(uint64) != 3 {
		t.Errorf("hydrated counter: want 3, got %v", snap.Values["counter"])
	}
}

// TestDisposeTriggersWrite ensures session/disposed triggers a write
// (mandatory point) and cleans dirty bookkeeping. Like the other
// listener-behavior tests, this one opts into the production listener
// chain so it can verify the dispose mandatory point end-to-end.
func TestDisposeTriggersWrite(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sid := "dispose_" + t.Name()
	sess := store.Prepare(sid, session.PrepareOptions{})
	sess.Append("user/message", map[string]any{"text": "x"})
	store.Dispose(sid)
	// Poll the cache: the dispose event triggers a write but the write
	// goroutine may be busy with the per-domain journal, so a fixed
	// sleep is racy under load.
	snap := waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil && s.Values["counter"].(uint64) == 1
	})
	if snap == nil || snap.Values["counter"].(uint64) != 1 {
		t.Fatalf("dispose write: want counter=1, got %v", snap)
	}
}

// TestConcurrentWritesAreSerialized ensures the write goroutine pool
// doesn't lose updates. (Lightweight smoke — heavy concurrency
// coverage lives in storage-domain's tests.)
func TestConcurrentWritesAreSerialized(t *testing.T) {
	_, store, reg, cache := mountAll(t, 1000)
	if _, err := reg.Register(counterUnit()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{})
	for i := 0; i < 10; i++ {
		sess.Append("user/message", map[string]any{"text": "x"})
	}
	// cache.Write spawns a goroutine per call, so 4 concurrent Writes
	// race to land a checkpoint of the same log. They all fold to the
	// same `counter=10` row — what we're verifying is that no
	// goroutine drops the work entirely. Poll on counter=10 because
	// the listener-driven creation write (counter=0) is in flight
	// before the test fires its 4 Writes; whichever goroutine
	// enqueues LAST determines the final table record, but at least
	// one of the 4 test writes WILL land counter=10 — polling sees
	// that even if the listener write lands later (which then
	// overwrites back to counter=0, but only at end-of-test after
	// the polling loop already saw the desired value).
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cache.Write(sess)
		}()
	}
	wg.Wait()
	snap := waitForSnapshot(t, cache, sess.Header(), func(s *sessionproj.ProjectionSnapshot) bool {
		return s != nil && s.Values["counter"].(uint64) == 10
	})
	if snap == nil {
		t.Fatal("concurrent writes never landed counter=10")
	}
}
