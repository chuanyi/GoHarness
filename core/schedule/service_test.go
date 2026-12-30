package schedule

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/core/storage"
	"go-harness/llm/llm"
)

// stubAgent logs follow-ups straight into its session like an idle agent
// claiming them.
type stubAgent struct {
	agent.Agent
	id   string
	sess *session.Session
	mu   sync.Mutex
	got  []llm.Message
}

func (a *stubAgent) ID() string                { return a.id }
func (a *stubAgent) Session() *session.Session { return a.sess }
func (a *stubAgent) Status() string            { return "idle" }
func (a *stubAgent) Followup(m llm.Message) error {
	a.mu.Lock()
	a.got = append(a.got, m)
	a.mu.Unlock()
	a.sess.Append("user/message", m)
	return nil
}

type stubResolver struct{ agents map[string]*stubAgent }

func (r stubResolver) ResolveAgent(id string) (agent.Agent, error) { return r.agents[id], nil }

type harness struct {
	ctx   *cordis.Context
	dir   string
	svc   *Service
	agent *stubAgent
	clock time.Time
	mu    sync.Mutex
}

func (h *harness) now() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.clock }
func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

func newHarness(t *testing.T, dir string) *harness {
	t.Helper()
	ctx := cordis.New()
	t.Cleanup(func() { _ = ctx.Dispose() })
	pst := persistence.NewStore(ctx, t.TempDir())
	if _, err := ctx.Provide("sessionPersistence", pst, nil); err != nil {
		t.Fatal(err)
	}
	sess := session.FromLog(session.Header{ID: "sess-1"}, nil)
	pst.Track(sess)
	a := &stubAgent{id: "sess-1", sess: sess}
	if _, err := ctx.Provide("sessionController", stubResolver{map[string]*stubAgent{"sess-1": a}}, nil); err != nil {
		t.Fatal(err)
	}
	dom, err := storage.NewStore(dir).Domain(StorageDomain)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{ctx: ctx, dir: dir, agent: a, clock: time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)}
	svc, err := newService(ctx, dom, RetentionBounds{Days: 30, Records: 200})
	if err != nil {
		t.Fatal(err)
	}
	svc.now = h.now
	svc.runtime = newHostRuntime(svc)
	t.Cleanup(svc.stop)
	h.svc = svc
	return h
}

func (h *harness) waitDelivered(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.agent.mu.Lock()
		got := len(h.agent.got)
		h.agent.mu.Unlock()
		if got >= n {
			// Let the commit that follows the flush land.
			h.svc.opMu.Lock()
			h.svc.opMu.Unlock() //nolint:staticcheck // barrier
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d deliveries", n)
}

func TestServiceCrudAndReopen(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, dir)
	changed := 0
	_, _ = cordis.On(h.ctx, ChangedEvent, func(struct{}) { changed++ })
	rec, err := h.svc.Create("sess-1", CreateRequest{Prompt: "stand up", Title: "Stretch", EverySeconds: 3600})
	if err != nil || !strings.HasPrefix(string(rec.ID), "schedule-") {
		t.Fatalf("create = %+v, %v", rec, err)
	}
	if _, err := h.svc.Create("sess-1", CreateRequest{Prompt: "p", Title: "t", EverySeconds: 3600, AfterSeconds: 5}); codeOf(err) != CodeInvalidSelector {
		t.Fatalf("two selectors = %v", err)
	}
	if list := h.svc.List("sess-1"); len(list) != 1 || list[0].ID != rec.ID {
		t.Fatalf("list = %+v", list)
	}
	if list := h.svc.List("other"); len(list) != 0 {
		t.Fatalf("foreign list = %+v", list)
	}
	if res, _ := h.svc.Delete("other", rec.ID); res.Deleted || res.Code != CodeNotFound {
		t.Fatalf("foreign delete = %+v", res)
	}
	title := "Stretch more"
	res, err := h.svc.Update(UpdateRequest{SessionID: "sess-1", ID: rec.ID, Expected: normalizeJSON(rec), Title: &title})
	if err != nil || res.Record == nil || res.Record.Title != title || res.Record.ScheduledAt != rec.ScheduledAt {
		t.Fatalf("update = %+v, %v", res, err)
	}
	if changed != 2 {
		t.Fatalf("schedule/changed fired %d times, want 2", changed)
	}
	catalog, _ := json.Marshal(h.svc.Catalog())
	if !strings.Contains(string(catalog), `"sessionId":"sess-1"`) || !strings.Contains(string(catalog), `"status":"active"`) {
		t.Fatalf("catalog = %s", catalog)
	}

	// A fresh service over the same storage reads the task back.
	dom, _ := storage.NewStore(dir).Domain(StorageDomain)
	again, err := newService(h.ctx, dom, RetentionBounds{Days: 30, Records: 200})
	if err != nil {
		t.Fatal(err)
	}
	if list := again.List("sess-1"); len(list) != 1 || list[0].Title != title {
		t.Fatalf("reopened list = %+v", list)
	}
	if err := h.svc.StopSession("sess-1"); err != nil || len(h.svc.List("sess-1")) != 0 {
		t.Fatalf("stop session left tasks: %v", err)
	}
}

// TestRuntimeDeliversOneShotAndRecurringBatch: a due one-shot is
// delivered alone and retired; due recurring tasks of one Session share
// one batch message and advance past their latest occurrence.
func TestRuntimeDeliversOneShotAndRecurringBatch(t *testing.T) {
	h := newHarness(t, t.TempDir())
	one, err := h.svc.Create("sess-1", CreateRequest{Prompt: "call mom", Title: "Call", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := h.svc.Create("sess-1", CreateRequest{Prompt: "water", Title: "Water", EverySeconds: 600})
	b, _ := h.svc.Create("sess-1", CreateRequest{Prompt: "stretch", Title: "Stretch", EverySeconds: 900})
	h.advance(35 * time.Minute) // every-600 missed 3, every-900 missed 2
	h.svc.runtime.requestDrive()
	h.waitDelivered(t, 2)

	h.agent.mu.Lock()
	first, second := h.agent.got[0], h.agent.got[1]
	h.agent.mu.Unlock()
	texts := first.Content[0].Text + "\n" + second.Content[0].Text
	if !strings.Contains(texts, "[SCHEDULE REMINDER]") || !strings.Contains(texts, `"call mom"`) ||
		!strings.Contains(texts, "[SCHEDULE REMINDER BATCH]") || first.Source.Kind != SourceSchedule {
		t.Fatalf("messages = %q", texts)
	}
	oneTask, _ := h.svc.get(one.ID)
	if oneTask.Status != StatusInactive || oneTask.LastDelivery == nil || len(oneTask.DeliveryHistory.Records) != 1 {
		t.Fatalf("one-shot after delivery = %+v", oneTask)
	}
	at, _ := h.svc.get(a.ID)
	if at.Status != StatusActive || at.Record.ScheduledAt != "2026-09-28T10:40:00.000Z" || at.LastDelivery.ScheduledAt != "2026-09-28T10:30:00.000Z" {
		t.Fatalf("every-600 advanced to %+v", at)
	}
	bt, _ := h.svc.get(b.ID)
	if bt.Record.ScheduledAt != "2026-09-28T10:45:00.000Z" || bt.LastDelivery.MessageID != at.LastDelivery.MessageID {
		t.Fatalf("batch members must share one message: %+v / %+v", bt, at)
	}
	hist, err := h.svc.History(HistoryRequest{SessionID: "sess-1", ID: a.ID, Limit: 10})
	if err != nil || len(hist.Records) != 1 || hist.Records[0].Prompt != "water" {
		t.Fatalf("history = %+v, %v", hist, err)
	}
	if _, err := h.svc.History(HistoryRequest{SessionID: "sess-1", ID: a.ID, Limit: 0}); codeOf(err) != CodeInvalidRule {
		t.Fatalf("limit 0 = %v", err)
	}
	_ = context.Background
}
