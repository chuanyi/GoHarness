package sessionprojection_test

import (
	"reflect"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/subagent"
	"go-harness/util/wire"
)

func TestCatalogDelivery(t *testing.T) {
	for _, mode := range []string{"ordered", "gap", "snapshot", "state", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			ctx, store, r := mountSessions(t)
			def := subagent.CatalogProjectionDefinition()
			if _, err := r.Register(def); err != nil {
				t.Fatal(err)
			}
			s := store.Prepare("parent", session.PrepareOptions{})
			for i := 0; i < 21; i++ {
				s.Append("padding", nil)
			}
			add := func(id string) { subagent.EstablishCatalogChild(s, session.Header{ID: id}, "one-shot", "same") }
			var got [2][]int64
			var last [2]any
			for i := range got {
				stop := r.OnChanged(func(parent *session.Session, key string, v any, n int64) {
					if parent != s || key != def.Key {
						t.Errorf("unexpected session/key")
						return
					}
					got[i] = append(got[i], n)
					last[i] = v
				})
				defer stop()
			}
			add("a")
			// Commit 22 and 23 before the firehose receives 24. Explicit replay
			// delivers 22 before 23, then the original callbacks arrive as duplicates.
			_, err := cordis.On(ctx, session.InternalDispatch, func(p session.DispatchPayload) {
				switch p.Event.Seq {
				case 22:
					switch mode {
					case "gap":
						add("c")
					case "snapshot":
						r.Snapshot(s, nil)
					case "checkpoint":
						r.Checkpoint(s)
					case "state":
						r.StateOf(s, def.Key)
					}
				case 23:
					if mode == "gap" {
						s.Append("noop", nil)
						for _, ev := range s.Events()[22:24] {
							cordis.Emit(ctx, session.SessionEvent, session.EventPayload{SessionID: s.ID(), Event: ev})
						}
					}
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			add("b")
			if mode != "gap" {
				add("c")
				s.Append("noop", nil)
			}
			for _, ev := range s.Events()[21:] {
				cordis.Emit(ctx, session.SessionEvent, session.EventPayload{SessionID: s.ID(), Event: ev})
			}
			snap := r.Snapshot(s, nil)
			rows := snap.Values[def.Key].([]map[string]any)
			if snap.AsOfSeq != 24 || len(rows) != 3 || rows[0]["id"] != "a" || rows[1]["id"] != "b" || rows[2]["id"] != "c" {
				t.Fatal(snap)
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], []int64{21, 22, 23}) || !reflect.DeepEqual(last[i], rows) {
					t.Errorf("subscriber %d seq=%v live=%v snapshot=%v", i, got[i], last[i], rows)
				}
			}
		})
	}
}

func TestCatalogReentrantDeliveryAndRestore(t *testing.T) {
	_, store, r := mountSessions(t)
	def := subagent.CatalogProjectionDefinition()
	if _, err := r.Register(def); err != nil {
		t.Fatal(err)
	}
	a := store.Prepare("a", session.PrepareOptions{})
	b := store.Prepare("b", session.PrepareOptions{})
	add := func(s *session.Session, id string) {
		subagent.EstablishCatalogChild(s, session.Header{ID: id}, "one-shot", "same")
	}
	var seqs []int64
	stop := r.OnChanged(func(s *session.Session, key string, v any, n int64) {
		if s == a && n == 0 {
			add(b, "b1")
			add(a, "a2")
		}
		rows := v.([]map[string]any)
		for _, row := range rows {
			if row["id"].(string)[:1] != s.ID() {
				t.Fatal(rows)
			}
		}
		if s == a {
			seqs = append(seqs, n)
		}
	})
	add(a, "a1")
	stop()
	cp := r.Checkpoint(a)
	add(a, "a3")
	if !reflect.DeepEqual(seqs, []int64{0, 1}) {
		t.Fatal(seqs)
	}
	snap, _, err := r.Restore(cp, a.Events(), 0, a.Header())
	if err != nil || !reflect.DeepEqual(snap, r.Snapshot(a, nil)) {
		t.Fatal(snap, err)
	}
	var calls int
	defer r.OnChanged(func(s *session.Session, key string, v any, n int64) {
		calls++
		if s != b || n != 1 || len(v.([]map[string]any)) != 2 {
			t.Fatal(s, n, v)
		}
	})()
	add(b, "b2")
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestGapPreservesClearAcrossUnits(t *testing.T) {
	ctx, store, r := mountSessions(t)
	for _, key := range []string{"left", "right"} {
		_, err := r.Register(sessionproj.ProjectionDefinition{
			Key: key, Init: func(session.Header) any { return "seed" },
			Apply: func(v any, e session.Event) any {
				if e.Type == key {
					return nil
				}
				return v
			},
			View: func(v any) any { return v },
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	s := store.Prepare("clear", session.PrepareOptions{})
	var keys []string
	defer r.OnChanged(func(_ *session.Session, key string, v any, seq int64) {
		if v != nil || seq != int64(len(keys)) {
			t.Errorf("unexpected clear %s %v at %d", key, v, seq)
		}
		keys = append(keys, key)
	})()
	_, err := cordis.On(ctx, session.InternalDispatch, func(p session.DispatchPayload) {
		switch p.Event.Type {
		case "left":
			s.Append("right", nil)
		case "right":
			s.Append("noop", nil)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Append("left", nil)
	if !reflect.DeepEqual(keys, []string{"left", "right"}) {
		t.Fatal(keys)
	}
}

// Parents receive no more events after discovery. Child terminal events
// must neither repair nor disturb either parent's live catalog.
func TestConcurrentCatalogQuiescence(t *testing.T) {
	_, store, r := mountSessions(t)
	def := subagent.CatalogProjectionDefinition()
	if _, err := r.Register(def); err != nil {
		t.Fatal(err)
	}
	parents := []*session.Session{store.Prepare("a", session.PrepareOptions{}), store.Prepare("b", session.PrepareOptions{})}
	start, end := make(chan struct{}), make(chan struct{})
	ready, done := make(chan struct{}, 6), make(chan struct{}, 6)
	type change struct {
		parent string
		rows   []map[string]any
	}
	changes := make(chan change, 12)
	defer r.OnChanged(func(s *session.Session, key string, v any, n int64) {
		changes <- change{s.ID(), v.([]map[string]any)}
	})()
	for _, p := range parents {
		for i, suffix := range []string{"1", "2", "3"} {
			child := store.Prepare(p.ID()+suffix, session.PrepareOptions{ParentSession: p.ID()})
			go func() {
				<-start
				subagent.EstablishCatalogChild(p, child.Header(), "one-shot", "same")
				child.Append("turn/start", map[string]any{"turn": 1})
				ready <- struct{}{}
				<-end
				child.Append("turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": []string{"completed", "error", wire.Canceled}[i]}})
				done <- struct{}{}
			}()
		}
	}
	close(start)
	for range 6 {
		<-ready
	}
	live := map[string][]map[string]any{}
	for len(changes) > 0 {
		c := <-changes
		if len(c.rows) != len(live[c.parent])+1 {
			t.Errorf("non-monotonic %v", c)
		}
		live[c.parent] = c.rows
	}
	close(end)
	for range 6 {
		<-done
	}
	if len(changes) != 0 {
		t.Fatal("terminal events changed catalog")
	}
	for _, p := range parents {
		rows := live[p.ID()]
		if len(rows) != 3 || !reflect.DeepEqual(rows, r.Snapshot(p, nil).Values[def.Key]) {
			t.Fatalf("parent %s live=%v", p.ID(), rows)
		}
		want := map[string]bool{p.ID() + "1": true, p.ID() + "2": true, p.ID() + "3": true}
		for _, row := range rows {
			delete(want, row["id"].(string))
		}
		if len(want) > 0 {
			t.Fatal(want)
		}
	}
}
