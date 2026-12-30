package schedule

import (
	"context"
	"fmt"
	"sync"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	"go-harness/llm/llm"
)

// SourceSchedule is the message source kind of a delivered reminder (dsh
// MessageSourceMap['schedule']).
const SourceSchedule = "schedule"

// maxTimerDelay bounds one timer arm (dsh MAX_TIMER_DELAY_MS).
const maxTimerDelay = 2_147_483_647 * time.Millisecond

// AgentResolver resumes the live Agent of a Session, restoring a cold
// one (dsh sessionController.resolveAgent). The session-controller
// serves it as "sessionController".
type AgentResolver interface {
	ResolveAgent(sessionID string) (agent.Agent, error)
}

// hostRuntime owns at most one timer over the stored tasks; delivery
// shares the service's write queue (dsh ScheduleRuntime).
type hostRuntime struct {
	svc *Service

	mu        sync.Mutex
	timer     *time.Timer
	requested bool
	running   bool
	stopping  bool
	done      chan struct{}
}

func newHostRuntime(svc *Service) *hostRuntime { return &hostRuntime{svc: svc} }

// requestDrive recomputes the nearest obligation after startup or a
// durable change.
func (r *hostRuntime) requestDrive() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping {
		return
	}
	r.requested = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	if r.running {
		return
	}
	r.running = true
	r.done = make(chan struct{})
	go r.loop(r.done)
}

func (r *hostRuntime) loop(done chan struct{}) {
	defer close(done)
	for {
		r.mu.Lock()
		if !r.requested || r.stopping {
			r.running = false
			r.mu.Unlock()
			return
		}
		r.requested = false
		r.mu.Unlock()
		r.svc.opMu.Lock()
		r.drive()
		r.svc.opMu.Unlock()
	}
}

// dispose stops the timer and waits for an accepted delivery.
func (r *hostRuntime) dispose() {
	r.mu.Lock()
	r.stopping = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (r *hostRuntime) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

// drive delivers every due task, then arms the timer for the nearest
// remaining target. Caller holds the write queue.
func (r *hostRuntime) drive() {
	s := r.svc
	failed := map[ScheduleID]bool{}
	handled := map[ScheduleID]bool{}
	scanNow := s.now().UnixMilli()
	var due []Task
	for _, t := range s.snapshot() {
		if t.Status == StatusActive && parseInstant(t.Record.ScheduledAt) <= scanNow {
			due = append(due, t)
		}
	}
	for _, t := range due {
		if r.isStopping() {
			return
		}
		if handled[t.Record.ID] {
			continue
		}
		group := []Task{t}
		if t.Record.IsRecurring() {
			group = group[:0]
			for _, c := range due {
				if c.SessionID == t.SessionID && c.Record.IsRecurring() {
					group = append(group, c)
				}
			}
		}
		for _, m := range group {
			handled[m.Record.ID] = true
		}
		pending, err := r.deliver(t, group)
		if err != nil {
			failedAt := s.now().UnixMilli()
			var ids []string
			for _, m := range pending {
				ids = append(ids, string(m.Record.ID))
				if parseInstant(m.Record.ScheduledAt) <= failedAt {
					failed[m.Record.ID] = true
				}
			}
			s.ctx.Logger().Warn(fmt.Sprintf("schedule: reminders %q were not acknowledged: %v", ids, err))
		}
	}
	if r.isStopping() {
		return
	}
	next := int64(-1)
	for _, t := range s.snapshot() {
		if t.Status != StatusActive || failed[t.Record.ID] {
			continue
		}
		if at := parseInstant(t.Record.ScheduledAt); next < 0 || at < next {
			next = at
		}
	}
	if next < 0 {
		return
	}
	delay := time.Duration(next-s.now().UnixMilli()) * time.Millisecond
	if delay < 0 {
		delay = 0
	}
	if delay > maxTimerDelay {
		delay = maxTimerDelay
	}
	r.mu.Lock()
	if !r.stopping {
		r.timer = time.AfterFunc(delay, r.requestDrive)
	}
	r.mu.Unlock()
}

// deliver enqueues one task (or one Session's recurring group) as a
// follow-up, waits for Session persistence, then retires or advances
// the members. It returns the members left uncommitted on failure.
func (r *hostRuntime) deliver(lead Task, group []Task) ([]Task, error) {
	s := r.svc
	resolver, ok := cordis.GetAs[AgentResolver](s.ctx, "sessionController")
	if !ok {
		return group, fmt.Errorf("session controller unavailable")
	}
	a, err := resolver.ResolveAgent(lead.SessionID)
	if err != nil {
		return group, err
	}
	if r.isStopping() {
		return nil, nil
	}
	now := s.now().UnixMilli()
	// Session restoration can span a wall-clock rollback: future members
	// keep their timer obligation.
	var admitted []Task
	for _, m := range group {
		if parseInstant(m.Record.ScheduledAt) <= now {
			admitted = append(admitted, m)
		}
	}
	if len(admitted) == 0 {
		return nil, nil
	}
	type occ struct {
		task Task
		o    Occurrence
	}
	var occs []occ
	var text string
	if lead.Record.IsRecurring() {
		var batch []BatchReminder
		for _, m := range admitted {
			o, err := ResolveOccurrence(m.Record, now)
			if err != nil {
				return admitted, err
			}
			occs = append(occs, occ{m, o})
			batch = append(batch, BatchReminder{Record: m.Record, OccurrenceAt: o.OccurrenceAt})
		}
		text = RenderRecurringBatchFraming(batch)
	} else {
		text = RenderReminderFraming(lead.Record)
	}
	msg := llm.NewMessage(llm.RoleUser, []llm.ContentBlock{llm.NewTextBlock(text)}, llm.Source{Kind: SourceSchedule})
	if err := a.Followup(msg); err != nil {
		return admitted, err
	}
	if err := flushDelivered(s.ctx, a.Session(), msg.ID); err != nil {
		return admitted, err
	}
	deliveredAt := formatInstant(s.now().UnixMilli())
	committed := map[ScheduleID]bool{}
	remaining := func() []Task {
		var out []Task
		for _, m := range admitted {
			if !committed[m.Record.ID] {
				out = append(out, m)
			}
		}
		return out
	}
	if !lead.Record.IsRecurring() {
		t := appendDelivery(lead, DeliveryReceipt{ScheduledAt: lead.Record.ScheduledAt, DeliveredAt: deliveredAt, MessageID: msg.ID}, s.retention)
		t.Status = StatusInactive
		if err := s.put(t); err != nil {
			return remaining(), err
		}
		committed[lead.Record.ID] = true
		s.emitChanged()
	}
	for _, c := range occs {
		t := appendDelivery(c.task, DeliveryReceipt{ScheduledAt: c.o.OccurrenceAt, DeliveredAt: deliveredAt, MessageID: msg.ID}, s.retention)
		if c.o.NextScheduledAt == "" {
			t.Record.ScheduledAt, t.Status = c.o.OccurrenceAt, StatusInactive
		} else {
			t.Record.ScheduledAt = c.o.NextScheduledAt
		}
		if err := s.put(t); err != nil {
			return remaining(), err
		}
		committed[c.task.Record.ID] = true
		s.emitChanged()
	}
	return nil, nil
}

// flushDelivered waits briefly for the follow-up to reach the Session
// log (an idle agent claims it at once; a busy one queues it for its
// next turn), then requires Session persistence to acknowledge. dsh logs
// an inbox splice synchronously; Go's inbox is in memory, so a reminder
// queued behind a long turn is acknowledged once persistence has flushed.
func flushDelivered(ctx *cordis.Context, sess *session.Session, messageID string) error {
	pst, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
	if !ok {
		return fmt.Errorf("Session persistence did not acknowledge the reminder") //nolint:staticcheck // dsh message
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !logged(sess, messageID) {
		time.Sleep(25 * time.Millisecond)
	}
	fctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return pst.Flush(fctx, sess)
}

func logged(sess *session.Session, messageID string) bool {
	if sess == nil {
		return false
	}
	events := sess.Events()
	for i := len(events) - 1; i >= 0 && i >= len(events)-20; i-- {
		ev := events[i]
		if ev.Type != "user/message" {
			continue
		}
		if m, ok := normalizeJSON(ev.Data).(map[string]any); ok && m["id"] == messageID {
			return true
		}
	}
	return false
}
