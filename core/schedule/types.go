// Package schedule is the Go port of @deepseek-ai/dsh-schedule 0.1.7:
// Host-wide durable reminders with shared human (Remote) and model (tool)
// management.
//
// The Host `schedule` storage domain owns active and ended tasks, each
// stored with its original Session id under a globally unique task id;
// only explicit deletion removes a task. One Host runtime scans the
// active tasks and delivers each due occurrence into its original
// Session as a follow-up (resuming the Session when needed). Reads,
// deletion and timing edits never activate a Session.
//
// Rules: `after` / `at` (one-shot), `every` (fixed rate), and the
// wall-clock rules `daily` / `weekly` / `cron` in an explicit IANA zone —
// a local time a zone skips is skipped for that date, a repeated local
// time fires once at the earlier instant. After downtime a recurring
// task delivers only its latest missed occurrence; due recurring tasks
// of one Session share one message.
//
// Historical `schedule/change` Session events (the 0.1.6 session-log
// model) stay readable but are not migrated: a Session carrying active
// legacy reminders only logs a warning (dsh AGENTS.md).
package schedule

import "encoding/json"

// ScheduleID is the stable globally unique task identity.
type ScheduleID string

// Rule kinds.
const (
	KindAfter  = "after"
	KindAt     = "at"
	KindEvery  = "every"
	KindDaily  = "daily"
	KindWeekly = "weekly"
	KindCron   = "cron"
)

// ScheduleRecord is one reminder rule and its committed target (dsh
// ScheduleRecord union, flattened). Kind selects which rule fields are
// meaningful; MarshalJSON emits exactly the variant's keys.
type ScheduleRecord struct {
	ID    ScheduleID
	Kind  string
	Title string
	// Prompt is the trimmed reminder content.
	Prompt string
	// AfterSeconds is the accepted delay (kind after).
	AfterSeconds int64
	// EverySeconds is the fixed interval (kind every).
	EverySeconds int64
	// Time is the local HH:mm:ss.SSS time (daily / weekly).
	Time string
	// TimeZone is the explicit IANA zone (daily / weekly / cron).
	TimeZone string
	// Weekdays are unique ascending ISO weekdays, Monday 1 … Sunday 7.
	Weekdays []int
	// Expression is the canonical five-field cron expression.
	Expression string
	// ScheduledAt is the committed next UTC target while active, or the
	// final occurrence when inactive (canonical RFC 3339 ms UTC).
	ScheduledAt string
}

// IsRecurring reports whether the record uses a recurring rule.
func (r ScheduleRecord) IsRecurring() bool {
	switch r.Kind {
	case KindEvery, KindDaily, KindWeekly, KindCron:
		return true
	}
	return false
}

// recordFields returns the variant's wire keys in dsh order.
func (r ScheduleRecord) recordFields() map[string]any {
	m := map[string]any{"id": string(r.ID), "kind": r.Kind}
	if r.Title != "" {
		m["title"] = r.Title
	}
	m["prompt"] = r.Prompt
	switch r.Kind {
	case KindAfter:
		m["afterSeconds"] = r.AfterSeconds
	case KindEvery:
		m["everySeconds"] = r.EverySeconds
	case KindDaily:
		m["time"], m["timeZone"] = r.Time, r.TimeZone
	case KindWeekly:
		weekdays := r.Weekdays
		if weekdays == nil {
			weekdays = []int{}
		}
		m["time"], m["timeZone"], m["weekdays"] = r.Time, r.TimeZone, weekdays
	case KindCron:
		m["expression"], m["timeZone"] = r.Expression, r.TimeZone
	}
	m["scheduledAt"] = r.ScheduledAt
	return m
}

// MarshalJSON emits the exact variant shape.
func (r ScheduleRecord) MarshalJSON() ([]byte, error) { return json.Marshal(r.recordFields()) }

// UnmarshalJSON strictly decodes a current Host record.
func (r *ScheduleRecord) UnmarshalJSON(data []byte) error {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	rec, err := DecodeScheduleRecord(raw)
	if err != nil {
		return err
	}
	*r = rec
	return nil
}

// Task statuses.
const (
	StatusActive   = "active"
	StatusInactive = "inactive"
)

// DeliveryReceipt is a durable Session inbox delivery acknowledgment, not
// model completion (dsh ScheduleDeliveryReceipt).
type DeliveryReceipt struct {
	ScheduledAt string `json:"scheduledAt"`
	DeliveredAt string `json:"deliveredAt"`
	MessageID   string `json:"messageId"`
}

// DeliveryRecord is a saved delivery with the immutable sent prompt.
type DeliveryRecord struct {
	DeliveryReceipt
	Prompt string `json:"prompt,omitempty"`
}

// DeliveryHistory is a task's retained delivery log.
type DeliveryHistory struct {
	Records                   []DeliveryRecord `json:"records"`
	EarlierRecordsUnavailable bool             `json:"earlierRecordsUnavailable"`
	EarlierRecordsPruned      bool             `json:"earlierRecordsPruned,omitempty"`
}

// Task is one stored row: a schedule bound to its original Session (dsh
// ScheduleTask).
type Task struct {
	SessionID       string           `json:"sessionId"`
	Record          ScheduleRecord   `json:"record"`
	Status          string           `json:"status"`
	LastDelivery    *DeliveryReceipt `json:"lastDelivery,omitempty"`
	DeliveryHistory *DeliveryHistory `json:"deliveryHistory,omitempty"`
}

// CatalogEntry is a browser-safe retained reminder with its Session
// binding (dsh ScheduleCatalogEntry: record fields flattened).
type CatalogEntry struct {
	Record       ScheduleRecord
	SessionID    string
	Status       string
	LastDelivery *DeliveryReceipt
}

// MarshalJSON flattens the record fields with the binding.
func (e CatalogEntry) MarshalJSON() ([]byte, error) {
	m := e.Record.recordFields()
	m["sessionId"] = e.SessionID
	m["status"] = e.Status
	if e.LastDelivery != nil {
		m["lastDelivery"] = e.LastDelivery
	}
	return json.Marshal(m)
}

// View is the model-facing view of one reminder (dsh ScheduleView).
type View struct {
	Record ScheduleRecord
	// State is "scheduled" while the target is future, else "overdue".
	State string
}

// MarshalJSON flattens the record fields with the timing state.
func (v View) MarshalJSON() ([]byte, error) {
	m := v.Record.recordFields()
	m["state"] = v.State
	m["deliveryMode"] = "host"
	return json.Marshal(m)
}

// ToolError is the closed Schedule management error (dsh
// ScheduleToolError).
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error codes.
const (
	CodeInvalidPrompt    = "invalid_prompt"
	CodeInvalidSelector  = "invalid_selector"
	CodeInvalidRule      = "invalid_rule"
	CodeInvalidTimeZone  = "invalid_time_zone"
	CodeNotFuture        = "not_future"
	CodeTimeOutOfRange   = "time_out_of_range"
	CodeFrequencyTooHigh = "frequency_too_high"
	CodeInternal         = "internal_error"

	CodeNotFound       = "schedule_not_found"
	CodeEnded          = "schedule_ended"
	CodeConflict       = "schedule_conflict"
	CodeCursorNotFound = "delivery_cursor_not_found"
)

// InputError is a model- or human-supplied rule that cannot become a
// record (dsh ScheduleInputError).
type InputError struct {
	Code    string
	Message string
}

func (e *InputError) Error() string { return e.Message }

func inputErr(code, msg string) *InputError { return &InputError{Code: code, Message: msg} }

// LogError is malformed durable Schedule data (dsh ScheduleLogError).
type LogError struct{ Message string }

func (e *LogError) Error() string { return e.Message }

func logErr(msg string) *LogError { return &LogError{Message: msg} }

// LocalAtInput is a structured local-calendar absolute selector.
type LocalAtInput struct {
	Date     string `json:"date"`
	Time     string `json:"time"`
	TimeZone string `json:"time_zone"`
}

// CreateRequest is one reminder creation (dsh ScheduleCreateRequest).
// Selectors are raw decoded JSON so validation can report the dsh
// diagnostics for wrong shapes; exactly one must be set.
type CreateRequest struct {
	Prompt       string
	Title        string
	AfterSeconds any
	At           any
	EverySeconds any
	Daily        any
	Weekly       any
	Cron         any
}

// TimingChange is a timing-only edit (dsh ScheduleTimingChange): Kind is
// at|every|daily|weekly|cron and Value the matching selector.
type TimingChange struct {
	Kind  string
	Value any
}

// UpdateRequest is a compare-and-update within the original binding.
type UpdateRequest struct {
	SessionID string
	ID        ScheduleID
	// Expected is the complete record observed when editing began.
	Expected any
	Change   *TimingChange
	Title    *string
	Prompt   *string
}

// UpdateResult is the update outcome: Record set for a current record
// (Updated reports a mutation), Code set for a non-mutating miss, Err
// for invalid input.
type UpdateResult struct {
	ID      ScheduleID
	Updated bool
	Record  *ScheduleRecord
	Code    string
	Err     *ToolError
}

// MarshalJSON emits the dsh union shape.
func (u UpdateResult) MarshalJSON() ([]byte, error) {
	switch {
	case u.Err != nil:
		return json.Marshal(u.Err)
	case u.Record != nil:
		return json.Marshal(map[string]any{"id": string(u.ID), "updated": u.Updated, "record": *u.Record})
	default:
		return json.Marshal(map[string]any{"id": string(u.ID), "updated": false, "code": u.Code})
	}
}

// DeleteResult is the delete outcome (dsh ScheduleDeleteResult).
type DeleteResult struct {
	ID      ScheduleID `json:"id"`
	Deleted bool       `json:"deleted"`
	Code    string     `json:"code,omitempty"`
}

// HistoryRequest is a bounded saved-delivery query.
type HistoryRequest struct {
	SessionID string
	ID        ScheduleID
	Limit     int
	Before    string
}

// RetentionBounds are the configured delivery-history limits.
type RetentionBounds struct {
	Days    int `json:"days"`
	Records int `json:"records"`
}

// HistoryResult is one newest-first page or a lookup failure.
type HistoryResult struct {
	ID                        ScheduleID
	Code                      string
	Records                   []DeliveryRecord
	EarlierRecordsUnavailable bool
	EarlierRecordsPruned      bool
	Retention                 RetentionBounds
	NextBefore                string
}

// MarshalJSON emits the dsh union shape.
func (h HistoryResult) MarshalJSON() ([]byte, error) {
	if h.Code != "" {
		return json.Marshal(map[string]any{"id": string(h.ID), "code": h.Code})
	}
	records := h.Records
	if records == nil {
		records = []DeliveryRecord{}
	}
	m := map[string]any{
		"id": string(h.ID), "records": records,
		"earlierRecordsUnavailable": h.EarlierRecordsUnavailable,
		"earlierRecordsPruned":      h.EarlierRecordsPruned,
		"retention":                 h.Retention,
	}
	if h.NextBefore != "" {
		m["nextBefore"] = h.NextBefore
	}
	return json.Marshal(m)
}

// SessionActivityItem is one active task for archive admission.
type SessionActivityItem struct {
	ID    string
	Label string
}
