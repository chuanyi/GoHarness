package schedule

import (
	"errors"
	"reflect"
	"strings"
	"time"
)

var timingSelectors = map[string]string{
	KindAt: "at", KindEvery: "every_seconds", KindDaily: "daily", KindWeekly: "weekly", KindCron: "cron",
}

// DecodeTimingChange validates an untrusted wire timing change: exactly
// `kind` plus its matching selector (dsh validateChange).
func DecodeTimingChange(v any) (*TimingChange, error) {
	m, ok := asMap(v)
	if !ok {
		return nil, inputErr(CodeInvalidRule, "Timing change must be an object with exactly one supported timing selector.")
	}
	kind, _ := m["kind"].(string)
	sel, known := timingSelectors[kind]
	if !known || !hasExactKeys(m, "kind", sel) {
		return nil, inputErr(CodeInvalidRule, "Timing change must contain exactly kind and its matching timing selector.")
	}
	return &TimingChange{Kind: kind, Value: m[sel]}, nil
}

func withContent(cur ScheduleRecord, title, prompt string) ScheduleRecord {
	if title == cur.Title && prompt == cur.Prompt {
		return cur
	}
	cur.Title, cur.Prompt = title, prompt
	return cur
}

// changedRecord applies a timing change after the expected record
// matched; an equivalent normalized timing keeps the committed target.
func changedRecord(cur ScheduleRecord, title, prompt string, ch *TimingChange, now int64) (ScheduleRecord, error) {
	if ch == nil {
		return withContent(cur, title, prompt), nil
	}
	switch ch.Kind {
	case KindAt:
		if cur.Kind == KindAfter || cur.Kind == KindAt {
			if t, err := ParseAtInput(ch.Value); err == nil && t == parseInstant(cur.ScheduledAt) {
				return withContent(cur, title, prompt), nil
			}
		}
		return CreateAt(cur.ID, prompt, ch.Value, now, title)
	case KindEvery:
		if n, ok := asInt(ch.Value); ok && cur.Kind == KindEvery && n == cur.EverySeconds {
			return withContent(cur, title, prompt), nil
		}
		return CreateEvery(cur.ID, prompt, ch.Value, now, title)
	case KindDaily:
		if cur.Kind == KindDaily {
			ts, zone, err := parseDaily(ch.Value)
			if err != nil {
				return ScheduleRecord{}, err
			}
			if ts == cur.Time && zone == cur.TimeZone {
				return withContent(cur, title, prompt), nil
			}
		}
		return CreateDaily(cur.ID, prompt, ch.Value, now, title)
	case KindWeekly:
		if cur.Kind == KindWeekly {
			ts, zone, days, err := parseWeekly(ch.Value)
			if err != nil {
				return ScheduleRecord{}, err
			}
			if ts == cur.Time && zone == cur.TimeZone && reflect.DeepEqual(days, cur.Weekdays) {
				return withContent(cur, title, prompt), nil
			}
		}
		return CreateWeekly(cur.ID, prompt, ch.Value, now, title)
	case KindCron:
		if cur.Kind == KindCron {
			expr, zone, err := parseCron(ch.Value)
			if err != nil {
				return ScheduleRecord{}, err
			}
			if expr == cur.Expression && zone == cur.TimeZone {
				return withContent(cur, title, prompt), nil
			}
		}
		return CreateCron(cur.ID, prompt, ch.Value, now, title)
	}
	return ScheduleRecord{}, inputErr(CodeInvalidRule, "Timing change must contain exactly kind and its matching timing selector.")
}

// ResolveUpdate compares the complete observed record and resolves one
// name / instruction / timing update from a single now sample (dsh
// resolveScheduleUpdate).
func ResolveUpdate(cur ScheduleRecord, req UpdateRequest, now int64) UpdateResult {
	expected, err := DecodeScheduleRecord(normalizeJSON(req.Expected))
	if err != nil {
		return UpdateResult{Err: &ToolError{Code: CodeInvalidRule, Message: "expected must be a complete valid Schedule record."}}
	}
	if !reflect.DeepEqual(cur, expected) {
		return UpdateResult{ID: cur.ID, Code: CodeConflict}
	}
	title := cur.Title
	if req.Title != nil {
		if title, err = ScheduleTitle(*req.Title); err != nil {
			return UpdateResult{Err: toolErrorOf(err)}
		}
	}
	prompt := cur.Prompt
	if req.Prompt != nil {
		if prompt = strings.TrimSpace(*req.Prompt); prompt == "" {
			return UpdateResult{Err: &ToolError{Code: CodeInvalidPrompt, Message: "prompt must be non-empty after trimming."}}
		}
	}
	rec, err := changedRecord(cur, title, prompt, req.Change, now)
	if err != nil {
		return UpdateResult{Err: toolErrorOf(err)}
	}
	return UpdateResult{ID: cur.ID, Updated: !reflect.DeepEqual(rec, cur), Record: &rec}
}

// toolErrorOf maps input errors to their code and withholds internals.
func toolErrorOf(err error) *ToolError {
	var ie *InputError
	if errors.As(err, &ie) {
		return &ToolError{Code: ie.Code, Message: ie.Message}
	}
	return &ToolError{Code: CodeInternal, Message: "The schedule operation failed."}
}

const dayMs = int64(24 * time.Hour / time.Millisecond)

func historyOf(t Task) DeliveryHistory {
	if t.DeliveryHistory != nil {
		return *t.DeliveryHistory
	}
	h := DeliveryHistory{EarlierRecordsUnavailable: true}
	if t.LastDelivery != nil {
		h.Records = []DeliveryRecord{{DeliveryReceipt: *t.LastDelivery}}
	}
	return h
}

// appendDelivery records one acknowledged delivery and prunes the
// history to the retention bounds (dsh appendDelivery).
func appendDelivery(t Task, receipt DeliveryReceipt, bounds RetentionBounds) Task {
	h := historyOf(t)
	appended := append(append([]DeliveryRecord{}, h.Records...), DeliveryRecord{DeliveryReceipt: receipt, Prompt: t.Record.Prompt})
	floor := parseInstant(receipt.DeliveredAt) - int64(bounds.Days)*dayMs
	var kept []DeliveryRecord
	for _, r := range appended {
		if parseInstant(r.DeliveredAt) >= floor {
			kept = append(kept, r)
		}
	}
	if len(kept) > bounds.Records {
		kept = kept[len(kept)-bounds.Records:]
	}
	pruned := len(kept) != len(appended)
	t.LastDelivery = &receipt
	t.DeliveryHistory = &DeliveryHistory{
		Records:                   kept,
		EarlierRecordsUnavailable: h.EarlierRecordsUnavailable || pruned,
		EarlierRecordsPruned:      h.EarlierRecordsPruned || pruned,
	}
	return t
}

// historyPage reads one newest-first page (dsh deliveryHistoryPage).
func historyPage(t Task, req HistoryRequest, bounds RetentionBounds) HistoryResult {
	h := historyOf(t)
	end := len(h.Records)
	if req.Before != "" {
		end = -1
		for i, r := range h.Records {
			if r.MessageID == req.Before {
				end = i
				break
			}
		}
		if end == -1 {
			return HistoryResult{ID: req.ID, Code: CodeCursorNotFound}
		}
	}
	start := end - req.Limit
	if start < 0 {
		start = 0
	}
	page := make([]DeliveryRecord, 0, end-start)
	for i := end - 1; i >= start; i-- {
		page = append(page, h.Records[i])
	}
	res := HistoryResult{
		ID: req.ID, Records: page, EarlierRecordsUnavailable: h.EarlierRecordsUnavailable,
		EarlierRecordsPruned: h.EarlierRecordsPruned, Retention: bounds,
	}
	if len(page) > 0 && start > 0 {
		res.NextBefore = page[len(page)-1].MessageID
	}
	return res
}
