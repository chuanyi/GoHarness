package schedule

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"gocordis/cordis"

	"go-harness/core/storage"
	"go-harness/util/losslessjson"
)

// ServiceName is the cordis service key (dsh ctx.schedule).
const ServiceName = "schedule"

// StorageDomain is the Host storage domain holding the task table.
const StorageDomain = "schedule"

// ChangedEvent fires after every durable task-set change (dsh
// `schedule/changed`); the host bridge forwards it to browsers.
var ChangedEvent = cordis.NewEmitEvent[struct{}]("schedule/changed")

// Defaults of the delivery-history retention (dsh Config).
const (
	DefaultDeliveryHistoryDays    = 30
	DefaultDeliveryHistoryRecords = 200
)

// Service is the shared human/model management service (dsh
// ScheduleService). Reads, deletion and timing edits never activate a
// Session; every write runs under one FIFO lock shared with delivery.
type Service struct {
	ctx       *cordis.Context
	domain    *storage.Domain
	retention RetentionBounds
	now       func() time.Time

	// opMu serializes management writes and runtime delivery (dsh
	// serialize chain).
	opMu     sync.Mutex
	mu       sync.Mutex
	tasks    map[ScheduleID]Task
	order    []ScheduleID
	stopping bool
	runtime  *hostRuntime
}

// newService opens the storage domain and decodes every stored task;
// a malformed row or a key/id mismatch fails the open (dsh).
func newService(ctx *cordis.Context, domain *storage.Domain, retention RetentionBounds) (*Service, error) {
	s := &Service{ctx: ctx, domain: domain, retention: retention, now: time.Now, tasks: map[ScheduleID]Task{}}
	for _, key := range domain.List() {
		raw, _ := domain.Get(key)
		task, err := decodeTask(raw)
		if err != nil {
			return nil, fmt.Errorf("schedule: stored task %q: %w", key, err)
		}
		if string(task.Record.ID) != key {
			return nil, fmt.Errorf("schedule: stored task key %q differs from record id %q", key, task.Record.ID)
		}
		s.tasks[task.Record.ID] = task
		s.order = append(s.order, task.Record.ID)
	}
	return s, nil
}

// decodeTask strictly decodes one stored row.
func decodeTask(raw any) (Task, error) {
	b, err := losslessjson.Marshal(raw)
	if err != nil {
		return Task{}, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return Task{}, logErr("task must be an object")
	}
	for k := range m {
		switch k {
		case "sessionId", "record", "status", "lastDelivery", "deliveryHistory":
		default:
			return Task{}, logErr("unexpected task key " + k)
		}
	}
	var t Task
	if err := json.Unmarshal(b, &t); err != nil {
		return Task{}, err
	}
	if t.SessionID == "" {
		return Task{}, logErr("task sessionId must be non-empty")
	}
	switch t.Status {
	case "":
		t.Status = StatusActive
	case StatusActive, StatusInactive:
	default:
		return Task{}, logErr("task status must be active or inactive")
	}
	if h := t.DeliveryHistory; h != nil {
		seen := map[string]bool{}
		for _, r := range h.Records {
			if seen[r.MessageID] {
				return Task{}, logErr("Delivery history message identities must be unique within a task")
			}
			seen[r.MessageID] = true
		}
		if n := len(h.Records); n == 0 {
			if t.LastDelivery != nil {
				return Task{}, logErr("Last delivery must match the latest saved delivery receipt")
			}
		} else if t.LastDelivery == nil || *t.LastDelivery != h.Records[n-1].DeliveryReceipt {
			return Task{}, logErr("Last delivery must match the latest saved delivery receipt")
		}
	}
	return t, nil
}

func encodeTask(t Task) (losslessjson.Value, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	return losslessjson.Unmarshal(b)
}

// put persists one task durably, then publishes it in memory.
func (s *Service) put(t Task) error {
	v, err := encodeTask(t)
	if err != nil {
		return err
	}
	if err := s.domain.Set(string(t.Record.ID), v); err != nil {
		return err
	}
	s.mu.Lock()
	if _, ok := s.tasks[t.Record.ID]; !ok {
		s.order = append(s.order, t.Record.ID)
	}
	s.tasks[t.Record.ID] = t
	s.mu.Unlock()
	return nil
}

func (s *Service) remove(id ScheduleID) error {
	if err := s.domain.Delete(string(id)); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.tasks, id)
	for i, o := range s.order {
		if o == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	return nil
}

// snapshot returns every task in storage order.
func (s *Service) snapshot() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Task, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.tasks[id])
	}
	return out
}

func (s *Service) get(id ScheduleID) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	return t, ok
}

// serialize runs one write in the FIFO slot shared with delivery.
func (s *Service) serialize(work func() error) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return fmt.Errorf("Schedule service is stopping") //nolint:staticcheck // dsh message
	}
	return work()
}

// emitChanged fires the post-commit notification; listener failures are
// contained.
func (s *Service) emitChanged() {
	defer func() {
		if r := recover(); r != nil {
			s.ctx.Logger().Warn(fmt.Sprintf("schedule: schedule/changed listener failed: %v", r))
		}
	}()
	cordis.Emit(s.ctx, ChangedEvent, struct{}{})
}

func (s *Service) afterWrite() {
	s.emitChanged()
	if s.runtime != nil {
		s.runtime.requestDrive()
	}
}

func newScheduleID() ScheduleID {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return ScheduleID(fmt.Sprintf("schedule-%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

// Create stores a reminder bound to sessionID without activating it. The
// record is built from the clock read before the request joins the queue.
func (s *Service) Create(sessionID string, req CreateRequest) (ScheduleRecord, error) {
	count := 0
	for _, v := range []any{req.At, req.AfterSeconds, req.EverySeconds, req.Daily, req.Weekly, req.Cron} {
		if v != nil {
			count++
		}
	}
	if count != 1 {
		return ScheduleRecord{}, inputErr(CodeInvalidSelector, "Exactly one reminder selector is required.")
	}
	title, err := ScheduleTitle(req.Title)
	if err != nil {
		return ScheduleRecord{}, err
	}
	id, now := newScheduleID(), s.now().UnixMilli()
	var rec ScheduleRecord
	switch {
	case req.At != nil:
		rec, err = CreateAt(id, req.Prompt, req.At, now, title)
	case req.AfterSeconds != nil:
		rec, err = CreateAfter(id, req.Prompt, req.AfterSeconds, now, title)
	case req.EverySeconds != nil:
		rec, err = CreateEvery(id, req.Prompt, req.EverySeconds, now, title)
	case req.Daily != nil:
		rec, err = CreateDaily(id, req.Prompt, req.Daily, now, title)
	case req.Weekly != nil:
		rec, err = CreateWeekly(id, req.Prompt, req.Weekly, now, title)
	default:
		rec, err = CreateCron(id, req.Prompt, req.Cron, now, title)
	}
	if err != nil {
		return ScheduleRecord{}, err
	}
	err = s.serialize(func() error {
		if err := s.put(Task{SessionID: sessionID, Record: rec, Status: StatusActive,
			DeliveryHistory: &DeliveryHistory{Records: []DeliveryRecord{}}}); err != nil {
			return err
		}
		s.afterWrite()
		return nil
	})
	return rec, err
}

// List returns the Session's active records in storage order.
func (s *Service) List(sessionID string) []ScheduleRecord {
	out := []ScheduleRecord{}
	for _, t := range s.snapshot() {
		if t.SessionID == sessionID && t.Status == StatusActive {
			out = append(out, t.Record)
		}
	}
	return out
}

// Catalog returns every retained task with its binding, ordered by
// scheduledAt then id.
func (s *Service) Catalog() []CatalogEntry {
	out := []CatalogEntry{}
	for _, t := range s.snapshot() {
		out = append(out, CatalogEntry{Record: t.Record, SessionID: t.SessionID, Status: t.Status, LastDelivery: t.LastDelivery})
	}
	sortCatalog(out)
	return out
}

// History reads saved deliveries without touching the Session.
func (s *Service) History(req HistoryRequest) (HistoryResult, error) {
	if req.Limit < 1 || req.Limit > 100 {
		return HistoryResult{}, inputErr(CodeInvalidRule, "Delivery history limit must be a safe integer from 1 through 100.")
	}
	t, ok := s.get(req.ID)
	if !ok || t.SessionID != req.SessionID {
		return HistoryResult{ID: req.ID, Code: CodeNotFound}, nil
	}
	return historyPage(t, req, s.retention), nil
}

// Delete removes one task of the Session (queued messages stay).
func (s *Service) Delete(sessionID string, id ScheduleID) (DeleteResult, error) {
	var res DeleteResult
	err := s.serialize(func() error {
		t, ok := s.get(id)
		if !ok || t.SessionID != sessionID {
			res = DeleteResult{ID: id, Deleted: false, Code: CodeNotFound}
			return nil
		}
		if err := s.remove(id); err != nil {
			return err
		}
		res = DeleteResult{ID: id, Deleted: true}
		s.afterWrite()
		return nil
	})
	return res, err
}

// Update changes the name, instruction and timing of an active task
// under optimistic concurrency (dsh ScheduleService.update).
func (s *Service) Update(req UpdateRequest) (UpdateResult, error) {
	var res UpdateResult
	err := s.serialize(func() error {
		t, ok := s.get(req.ID)
		if !ok || t.SessionID != req.SessionID {
			res = UpdateResult{ID: req.ID, Code: CodeNotFound}
			return nil
		}
		if t.Status == StatusInactive {
			res = UpdateResult{ID: req.ID, Code: CodeEnded}
			return nil
		}
		res = ResolveUpdate(t.Record, req, s.now().UnixMilli())
		if res.Record == nil || !res.Updated {
			return nil
		}
		t.Record = *res.Record
		if err := s.put(t); err != nil {
			return err
		}
		s.afterWrite()
		return nil
	})
	return res, err
}

// ActiveFor lists the Session's active tasks for archive admission.
func (s *Service) ActiveFor(sessionID string) []SessionActivityItem {
	var out []SessionActivityItem
	for _, r := range s.List(sessionID) {
		out = append(out, SessionActivityItem{ID: string(r.ID), Label: r.Title})
	}
	return out
}

// StopSession deletes every active task of an archived Session inside
// the write queue, attempting every row (dsh stopSessionTasks).
func (s *Service) StopSession(sessionID string) error {
	return s.serialize(func() error {
		var failure error
		removed := false
		for _, r := range s.List(sessionID) {
			if err := s.remove(r.ID); err != nil {
				if failure == nil {
					failure = err
				}
				continue
			}
			removed = true
		}
		if removed {
			s.afterWrite()
		}
		return failure
	})
}

// stop closes the service after draining accepted delivery.
func (s *Service) stop() {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	if s.runtime != nil {
		s.runtime.dispose()
	}
	s.opMu.Lock()
	s.opMu.Unlock() //nolint:staticcheck // barrier: wait for the in-flight write
}
