package todo

// Tests for the per-session todo state + fold (dsh tool-todo stateSchema
// parity). The session log is the source of truth; the in-memory cache is a
// disposable fold projection reseeded on first access.

import (
	"testing"

	"go-harness/core/session"
	"go-harness/util/losslessjson"
)

func TestCounts(t *testing.T) {
	c := Counts([]TodoItem{
		{Content: "a", Status: StatusPending},
		{Content: "b", Status: StatusInProgress},
		{Content: "c", Status: StatusCompleted},
		{Content: "d", Status: StatusPending},
		{Content: "e", Status: StatusInProgress},
	})
	if c.Pending != 2 || c.InProgress != 2 || c.Completed != 1 {
		t.Fatalf("counts: %+v", c)
	}
}

func TestIsValidStatus(t *testing.T) {
	for _, ok := range []string{"pending", "in_progress", "completed"} {
		if !IsValidStatus(ok) {
			t.Fatalf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "done", "PENDING", "todo"} {
		if IsValidStatus(bad) {
			t.Fatalf("%q should be invalid", bad)
		}
	}
}

func TestValidateAcceptsCanonicalList(t *testing.T) {
	raw := []TodoItem{
		{Content: "  write the report  ", Status: StatusPending},
		{Content: "deploy", Status: StatusInProgress},
		{Content: "tag release", Status: StatusCompleted},
	}
	canonical, err := Validate(raw, true)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(canonical) != 3 {
		t.Fatalf("len = %d", len(canonical))
	}
	// dsh trims before validating non-empty; leading/trailing whitespace is
	// stripped from the canonical copy.
	if canonical[0].Content != "write the report" {
		t.Fatalf("trim: %q", canonical[0].Content)
	}
}

func TestValidateRejectsEmptyContent(t *testing.T) {
	_, err := Validate([]TodoItem{{Content: "   ", Status: StatusPending}}, true)
	if err == nil || err.Code != "invalid_todo" {
		t.Fatalf("expected invalid_todo on empty content, got %v", err)
	}
}

func TestValidateRejectsDuplicateContent(t *testing.T) {
	_, err := Validate([]TodoItem{
		{Content: "a", Status: StatusPending},
		{Content: "a", Status: StatusCompleted},
	}, true)
	if err == nil || err.Code != "invalid_todo" {
		t.Fatalf("expected invalid_todo on duplicate, got %v", err)
	}
	if err.Message == "" {
		t.Fatal("message missing")
	}
}

func TestValidateRejectsUnknownStatus(t *testing.T) {
	_, err := Validate([]TodoItem{{Content: "x", Status: "done"}}, true)
	if err == nil || err.Code != "invalid_todo" {
		t.Fatalf("expected invalid_todo on unknown status, got %v", err)
	}
}

func TestValidateEnforcesSingleActive(t *testing.T) {
	// allowParallel=false (single-active discipline) rejects two in_progress.
	_, err := Validate([]TodoItem{
		{Content: "a", Status: StatusInProgress},
		{Content: "b", Status: StatusInProgress},
	}, false)
	if err == nil || err.Code != "invalid_todo" {
		t.Fatalf("expected invalid_todo on multi-active under single-active policy, got %v", err)
	}
	// allowParallel=true accepts the same.
	if _, err := Validate([]TodoItem{
		{Content: "a", Status: StatusInProgress},
		{Content: "b", Status: StatusInProgress},
	}, true); err != nil {
		t.Fatalf("parallel policy should allow two in_progress: %v", err)
	}
}

func TestRegistryStateIsNilBeforeFirstWrite(t *testing.T) {
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	r := NewRegistry()
	if got := r.State(sess); got != nil {
		t.Fatalf("State before first write = %v, want nil", got)
	}
}

func TestRegistryCommitReplacesListAndSeedsCache(t *testing.T) {
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	r := NewRegistry()
	items := []TodoItem{
		{Content: "x", Status: StatusPending},
		{Content: "y", Status: StatusCompleted},
	}
	if prev := r.Commit(sess, items); prev != nil {
		t.Fatalf("first commit's prev = %v, want nil", prev)
	}

	// Second call must REPLACE, not append (dsh whole-list semantics).
	more := []TodoItem{{Content: "z", Status: StatusPending}}
	r.Commit(sess, more)
	got := r.State(sess)
	if len(got) != 1 || got[0].Content != "z" {
		t.Fatalf("after second commit: %+v", got)
	}

	// The session log must carry both whole-list snapshots (last-wins fold).
	var writes int
	for _, ev := range sess.Events() {
		if ev.Type == WriteEventType {
			writes++
		}
	}
	if writes != 2 {
		t.Fatalf("todo/write events = %d, want 2", writes)
	}
}

func TestRegistryStateReseedsFromLog(t *testing.T) {
	// Resume path: a fresh registry, given a session whose log already
	// contains todo/write events, must fold from the log (not start empty).
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	r1 := NewRegistry()
	r1.Commit(sess, []TodoItem{
		{Content: "carried-over", Status: StatusInProgress},
	})
	// Simulate process restart: brand-new registry, same session object.
	r2 := NewRegistry()
	got := r2.State(sess)
	if len(got) != 1 || got[0].Content != "carried-over" {
		t.Fatalf("resume fold lost the list: %+v", got)
	}
}

func TestRegistryForgetDropsCache(t *testing.T) {
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	r := NewRegistry()
	r.Commit(sess, []TodoItem{{Content: "x", Status: StatusPending}})
	r.Forget(sess.ID())
	// After Forget, a fresh cache entry is created on next State; the fold
	// still sees the log and returns the committed list. The point of Forget
	// is to release the cache reference, not to delete the durable record.
	if got := r.State(sess); len(got) != 1 {
		t.Fatalf("Forget broke the fold: %+v", got)
	}
}

func TestRegistryPerSessionIsolation(t *testing.T) {
	a := session.FromLog(session.Header{ID: "a"}, nil)
	b := session.FromLog(session.Header{ID: "b"}, nil)
	r := NewRegistry()
	r.Commit(a, []TodoItem{{Content: "A's todo", Status: StatusPending}})
	if got := r.State(b); got != nil {
		t.Fatalf("b sees a's todos: %+v", got)
	}
}

func TestFoldForProjectionEmptyLog(t *testing.T) {
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	if got := FoldForProjection(sess, 0); got != nil {
		t.Fatalf("empty log fold = %+v, want nil", got)
	}
}

func TestFoldForProjectionReturnsLatestWholeList(t *testing.T) {
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	sess.Append(WriteEventType, WriteEvent{Todos: []TodoItem{
		{Content: "old-1", Status: StatusPending},
		{Content: "old-2", Status: StatusCompleted},
	}})
	sess.Append(WriteEventType, WriteEvent{Todos: []TodoItem{
		{Content: "new-1", Status: StatusInProgress},
	}})
	got := FoldForProjection(sess, 0)
	if len(got) != 1 || got[0].Content != "new-1" {
		t.Fatalf("last-wins fold = %+v", got)
	}
}

func TestFoldForProjectionTurnStartClears(t *testing.T) {
	// dsh apply(): turn/start returns null (clears the projection); turn/end
	// keeps the finished checklist visible.
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	sess.Append(WriteEventType, WriteEvent{Todos: []TodoItem{
		{Content: "before turn", Status: StatusPending},
	}})
	if got := FoldForProjection(sess, 0); len(got) != 1 {
		t.Fatalf("pre-turn fold = %+v", got)
	}
	sess.Append("turn/start", map[string]any{"turn": 1})
	if got := FoldForProjection(sess, 0); got != nil {
		t.Fatalf("post-turn/start fold = %+v, want nil", got)
	}
	// A new write after the turn boundary re-populates the projection.
	sess.Append(WriteEventType, WriteEvent{Todos: []TodoItem{
		{Content: "after turn", Status: StatusInProgress},
	}})
	if got := FoldForProjection(sess, 0); len(got) != 1 || got[0].Content != "after turn" {
		t.Fatalf("post-write fold = %+v", got)
	}
	// turn/end (without a fresh turn/start) keeps the list visible.
	sess.Append("turn/end", map[string]any{"turn": 1})
	if got := FoldForProjection(sess, 0); len(got) != 1 || got[0].Content != "after turn" {
		t.Fatalf("post-turn/end fold = %+v", got)
	}
}

func TestFoldForProjectionForkSeedLength(t *testing.T) {
	// dsh fork semantics: a child folds only events at or after seedLength,
	// so it never inherits the parent's active checklist.
	sess := session.FromLog(session.Header{ID: "parent"}, nil)
	sess.Append(WriteEventType, WriteEvent{Todos: []TodoItem{
		{Content: "parent-only", Status: StatusPending},
	}})
	// Imagine 3 events happened in the parent; seedLength=3 means the child
	// sees only events from index 3 onward.
	seed := len(sess.Events())
	sess.Append(WriteEventType, WriteEvent{Todos: []TodoItem{
		{Content: "child-owned", Status: StatusPending},
	}})
	got := FoldForProjection(sess, seed)
	if len(got) != 1 || got[0].Content != "child-owned" {
		t.Fatalf("fork fold = %+v, want only the child-owned item", got)
	}
}

func TestFoldForProjectionSkipsMalformedEntry(t *testing.T) {
	// A malformed todo/write (one entry has empty content) must not abort the
	// fold; the well-formed entries still surface. This matches dsh's
	// validateShape invariant (which is a soft listener in go-harness): the
	// fold itself is fail-quiet.
	sess := session.FromLog(session.Header{ID: "s1"}, nil)
	// Build the payload by hand so we can include a malformed entry.
	bad := map[string]any{
		"todos": []any{
			map[string]any{"content": "ok", "status": "pending"},
			map[string]any{"content": "", "status": "completed"}, // empty
			map[string]any{"content": "fine", "status": "in_progress"},
		},
	}
	raw, err := losslessjson.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	v, err := losslessjson.Unmarshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	sess.Append(WriteEventType, v)
	got := FoldForProjection(sess, 0)
	if len(got) != 2 {
		t.Fatalf("malformed fold = %+v, want 2 entries", got)
	}
	if got[0].Content != "ok" || got[1].Content != "fine" {
		t.Fatalf("malformed fold content: %+v", got)
	}
}
