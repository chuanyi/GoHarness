package messagefeedback

import (
	"strings"
	"sync/atomic"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/llm/llm"
)

type fakeResolver struct {
	store *session.Store
	pst   *persistence.Store
	calls atomic.Int32
}

func (f *fakeResolver) Materialize(id string) (*session.Session, error) {
	f.calls.Add(1)
	s, err := f.pst.Load(id)
	if err != nil {
		return nil, err
	}
	f.store.Restore(s)
	f.pst.Track(s)
	return s, nil
}

type fixture struct {
	ctx   *cordis.Context
	svc   *Service
	store *session.Store
	pst   *persistence.Store
	res   *fakeResolver
	msgID string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	pst := persistence.NewStore(ctx, t.TempDir())
	// Every append marks the session dirty (the persistence plugin's
	// firehose listener does this in production).
	if _, err := cordis.On(ctx, session.SessionEvent, func(p session.EventPayload) {
		if s, ok := store.Get(p.SessionID); ok {
			pst.Track(s)
		}
	}); err != nil {
		t.Fatal(err)
	}
	sess := store.Prepare("s1", session.PrepareOptions{Cwd: "E:/w"})
	msg := llm.NewAssistantMessage([]llm.ContentBlock{llm.NewTextBlock("done")}, llm.Source{Kind: llm.SourceModel})
	sess.Append("assistant/message", map[string]any{"turn": 1, "step": 1, "message": msg})
	res := &fakeResolver{store: store, pst: pst}
	return &fixture{ctx: ctx, svc: New(ctx, store, pst, res, Config{MaxNoteBytes: 16}), store: store, pst: pst, res: res, msgID: msg.ID}
}

func ptr(s string) *string { return &s }

func okValue(t *testing.T, v any) any {
	t.Helper()
	m := v.(map[string]any)
	if m["ok"] != true {
		t.Fatalf("expected ok result, got %#v", m)
	}
	return m["value"]
}

func failCode(t *testing.T, v any) map[string]any {
	t.Helper()
	m := v.(map[string]any)
	if m["ok"] != false {
		t.Fatalf("expected rejected result, got %#v", m)
	}
	return m["error"].(map[string]any)
}

func TestPutListDeleteLifecycle(t *testing.T) {
	f := newFixture(t)
	v, rerr := f.svc.Put(putReq{SessionID: "s1", MessageID: f.msgID, Rating: "positive"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	first := okValue(t, v).(Item)
	if first.Version == "" || first.CreatedAt == 0 || first.UpdatedAt != first.CreatedAt {
		t.Fatalf("bad item %#v", first)
	}

	// Durable: the persisted log carries the put.
	loaded, err := f.pst.Load("s1")
	if err != nil {
		t.Fatal(err)
	}
	if got := CurrentItems("s1", loaded.Events()); len(got) != 1 || got[0].Version != first.Version {
		t.Fatalf("persisted items = %#v", got)
	}

	// Stale version (null while an item exists) → version-conflict carrying current.
	v, _ = f.svc.Put(putReq{SessionID: "s1", MessageID: f.msgID, Rating: "negative"})
	e := failCode(t, v)
	if e["code"] != "version-conflict" || e["current"].(Item).Version != first.Version {
		t.Fatalf("conflict = %#v", e)
	}

	// Matching no-op keeps the version and appends nothing.
	before := f.mustLive().EventsCount()
	v, _ = f.svc.Put(putReq{SessionID: "s1", MessageID: f.msgID, Rating: "positive", IfVersion: ptr(first.Version)})
	if okValue(t, v).(Item).Version != first.Version || f.mustLive().EventsCount() != before {
		t.Fatal("no-op put changed the log")
	}

	// Material update: new version, createdAt preserved, note + category kept.
	v, _ = f.svc.Put(putReq{SessionID: "s1", MessageID: f.msgID, Rating: "negative", Note: ptr("bad"), Category: ptr("task-result"), IfVersion: ptr(first.Version)})
	second := okValue(t, v).(Item)
	if second.Version == first.Version || second.CreatedAt != first.CreatedAt || second.Note != "bad" || second.Category != "task-result" {
		t.Fatalf("update = %#v", second)
	}

	v, _ = f.svc.List("s1")
	items := okValue(t, v).(map[string]any)["items"].([]Item)
	if len(items) != 1 || items[0] != second {
		t.Fatalf("list = %#v", items)
	}

	// Delete with a stale version conflicts; with the current one it succeeds.
	v, _ = f.svc.Delete(deleteReq{SessionID: "s1", MessageID: f.msgID, IfVersion: first.Version})
	if failCode(t, v)["code"] != "version-conflict" {
		t.Fatal("stale delete accepted")
	}
	v, _ = f.svc.Delete(deleteReq{SessionID: "s1", MessageID: f.msgID, IfVersion: second.Version})
	if okValue(t, v).(map[string]any)["absent"] != true {
		t.Fatal("delete not absent")
	}
	// Idempotent retry: absent succeeds without an event.
	before = f.mustLive().EventsCount()
	v, _ = f.svc.Delete(deleteReq{SessionID: "s1", MessageID: f.msgID, IfVersion: second.Version})
	okValue(t, v)
	if f.mustLive().EventsCount() != before {
		t.Fatal("retry delete appended")
	}
	v, _ = f.svc.List("s1")
	if n := len(okValue(t, v).(map[string]any)["items"].([]Item)); n != 0 {
		t.Fatalf("items after delete = %d", n)
	}
}

func (f *fixture) mustLive() *session.Session {
	s, ok := f.store.Get("s1")
	if !ok {
		panic("s1 not live")
	}
	return s
}

func TestPutFailures(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name string
		req  putReq
		code string
	}{
		{"blank note", putReq{SessionID: "s1", MessageID: f.msgID, Rating: "positive", Note: ptr("  ")}, "note-blank"},
		{"note too large", putReq{SessionID: "s1", MessageID: f.msgID, Rating: "positive", Note: ptr(strings.Repeat("é", 9))}, "note-too-large"},
		{"unknown target", putReq{SessionID: "s1", MessageID: "nope", Rating: "positive"}, "target-not-found"},
		{"unknown session", putReq{SessionID: "ghost", MessageID: f.msgID, Rating: "positive"}, "session-not-found"},
	}
	for _, c := range cases {
		v, rerr := f.svc.Put(c.req)
		if rerr != nil {
			t.Fatalf("%s: rpc error %v", c.name, rerr)
		}
		e := failCode(t, v)
		if e["code"] != c.code {
			t.Fatalf("%s: code = %v", c.name, e["code"])
		}
		if c.code == "note-too-large" && (e["actualBytes"] != 18 || e["maxBytes"] != 16) {
			t.Fatalf("note-too-large bytes = %#v", e)
		}
	}
}

// A persisted (cold) session is materialized, then served like a live one.
func TestColdSessionMaterialized(t *testing.T) {
	f := newFixture(t)
	if err := f.pst.Checkpoint("s1"); err != nil {
		t.Fatal(err)
	}
	f.store.Dispose("s1")
	v, _ := f.svc.Put(putReq{SessionID: "s1", MessageID: f.msgID, Rating: "positive"})
	okValue(t, v)
	if f.res.calls.Load() != 1 {
		t.Fatalf("materialize calls = %d", f.res.calls.Load())
	}
}

func TestCommittedFires(t *testing.T) {
	f := newFixture(t)
	var got atomic.Pointer[CommittedPayload]
	if _, err := cordis.OnParallel(f.ctx, Committed, func(p CommittedPayload) error {
		got.Store(&p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v, _ := f.svc.Put(putReq{SessionID: "s1", MessageID: f.msgID, Rating: "positive"})
	okValue(t, v)
	p := got.Load()
	if p == nil || p.Meta.ID != "s1" || p.Events[len(p.Events)-1].Type != EventPut {
		t.Fatalf("committed payload = %#v", p)
	}
}

// Feedback inherited through a fork belongs to the parent session.
func TestCurrentItemsIgnoresOtherSessions(t *testing.T) {
	events := []session.Event{
		{Type: EventPut, Data: map[string]any{"sessionId": "parent", "item": map[string]any{"messageId": "m", "rating": "positive", "version": "v", "createdAt": 1.0, "updatedAt": 1.0}}},
	}
	if n := len(CurrentItems("child", events)); n != 0 {
		t.Fatalf("child sees %d inherited items", n)
	}
	if n := len(CurrentItems("parent", events)); n != 1 {
		t.Fatalf("parent sees %d items", n)
	}
}
