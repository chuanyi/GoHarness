package schedule

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func ms(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}

func codeOf(err error) string {
	var ie *InputError
	if errors.As(err, &ie) {
		return ie.Code
	}
	return ""
}

func TestCreateOneShotAndEvery(t *testing.T) {
	now := ms("2026-09-28T10:00:00Z")
	r, err := CreateAfter("s1", "  drink water ", json.Number("90"), now, " Water ")
	if err != nil || r.Prompt != "drink water" || r.Title != "Water" || r.ScheduledAt != "2026-09-28T10:01:30.000Z" {
		t.Fatalf("after = %+v, %v", r, err)
	}
	r, err = CreateAt("s2", "p", "2026-09-28T20:00:00+08:00", now, "t")
	if err != nil || r.ScheduledAt != "2026-09-28T12:00:00.000Z" {
		t.Fatalf("at offset = %+v, %v", r, err)
	}
	r, err = CreateAt("s3", "p", map[string]any{"date": "2026-09-28", "time": "20:00:00", "time_zone": "Asia/Shanghai"}, now, "t")
	if err != nil || r.ScheduledAt != "2026-09-28T12:00:00.000Z" {
		t.Fatalf("at local = %+v, %v", r, err)
	}
	for _, tc := range []struct {
		err  error
		code string
	}{
		{func() error { _, e := CreateAt("x", "p", "2026-09-28T09:00:00Z", now, "t"); return e }(), CodeNotFuture},
		{func() error { _, e := CreateAt("x", "p", "2026-02-30T09:00:00Z", now, "t"); return e }(), CodeInvalidRule},
		{func() error { _, e := CreateEvery("x", "p", 59, now, "t"); return e }(), CodeFrequencyTooHigh},
		{func() error { _, e := CreateAfter("x", "p", 5, now, "  "); return e }(), CodeInvalidPrompt},
		{func() error {
			_, e := CreateDaily("x", "p", map[string]any{"time": "09:00:00", "time_zone": "Mars/Base"}, now, "t")
			return e
		}(), CodeInvalidTimeZone},
	} {
		if codeOf(tc.err) != tc.code {
			t.Fatalf("error %v, want code %s", tc.err, tc.code)
		}
	}
	if r, err := CreateEvery("s4", "p", 60, now, "t"); err != nil || r.ScheduledAt != "2026-09-28T10:01:00.000Z" {
		t.Fatalf("every = %+v, %v", r, err)
	}
}

// TestWallClockGapAndOverlap: a local time the zone skips is skipped for
// that date; a repeated local time fires at the earlier instant.
func TestWallClockGapAndOverlap(t *testing.T) {
	// America/New_York springs forward 2026-03-08 02:00 → 03:00.
	now := ms("2026-03-08T05:00:00Z") // 00:00 EST
	r, err := CreateDaily("d1", "p", map[string]any{"time": "02:30:00", "time_zone": "America/New_York"}, now, "t")
	if err != nil || r.ScheduledAt != "2026-03-09T06:30:00.000Z" || r.Time != "02:30:00.000" {
		t.Fatalf("gap day not skipped: %+v, %v", r, err)
	}
	// Falls back 2026-11-01 02:00 → 01:00: 01:30 happens twice.
	now = ms("2026-11-01T04:00:00Z") // 00:00 EDT
	r, err = CreateDaily("d2", "p", map[string]any{"time": "01:30:00", "time_zone": "America/New_York"}, now, "t")
	if err != nil || r.ScheduledAt != "2026-11-01T05:30:00.000Z" {
		t.Fatalf("overlap must pick the earlier (EDT) instant: %+v, %v", r, err)
	}
	if _, err := CreateAt("x", "p", map[string]any{"date": "2026-03-08", "time": "02:30:00", "time_zone": "America/New_York"}, ms("2026-01-01T00:00:00Z"), "t"); codeOf(err) != CodeInvalidRule {
		t.Fatalf("local at in a gap must be rejected, got %v", err)
	}
}

func TestWeeklyAndRecurringResolution(t *testing.T) {
	// 2026-09-28 is a Monday.
	now := ms("2026-09-28T02:00:00Z") // 10:00 Shanghai
	r, err := CreateWeekly("w", "p", map[string]any{"time": "09:00:00", "time_zone": "Asia/Shanghai", "weekdays": []any{json.Number("5"), json.Number("1")}}, now, "t")
	if err != nil || r.ScheduledAt != "2026-10-02T01:00:00.000Z" || len(r.Weekdays) != 2 || r.Weekdays[0] != 1 {
		t.Fatalf("weekly = %+v, %v", r, err)
	}
	// Downtime across three occurrences: only the latest is delivered.
	o, err := ResolveOccurrence(r, ms("2026-10-12T03:00:00Z")) // Mon 11:00
	if err != nil || o.OccurrenceAt != "2026-10-12T01:00:00.000Z" || o.NextScheduledAt != "2026-10-16T01:00:00.000Z" {
		t.Fatalf("weekly occurrence = %+v, %v", o, err)
	}
	every := ScheduleRecord{ID: "e", Kind: KindEvery, EverySeconds: 600, ScheduledAt: "2026-09-28T10:00:00.000Z"}
	o, _ = ResolveOccurrence(every, ms("2026-09-28T10:35:00Z"))
	if o.OccurrenceAt != "2026-09-28T10:30:00.000Z" || o.NextScheduledAt != "2026-09-28T10:40:00.000Z" {
		t.Fatalf("every occurrence = %+v", o)
	}
}

func TestCronCanonicalAndMatching(t *testing.T) {
	for in, want := range map[string]string{
		"*/15 9-17 * * 1-5": "*/15 9-17 * * 1-5",
		"0 0 * * 7":         "0 0 * * 0",
		"0,30 8 1-31 * *":   "0-30/30 8 1-31 * *",
		"5 4 * * 0,7":       "5 4 * * 0",
	} {
		if got, err := CanonicalizeCronExpression(in); err != nil || got != want {
			t.Fatalf("canonical(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := CanonicalizeCronExpression("0 0 * *"); codeOf(err) != CodeInvalidRule {
		t.Fatalf("four fields must be rejected: %v", err)
	}
	// Both day fields restricted → Vixie OR: the 1st OR any Friday.
	now := ms("2026-09-28T00:00:00Z") // Monday
	r, err := CreateCron("c", "p", map[string]any{"expression": "0 9 1 * 5", "time_zone": "UTC"}, now, "t")
	if err != nil || r.ScheduledAt != "2026-10-01T09:00:00.000Z" {
		t.Fatalf("cron OR = %+v, %v", r, err)
	}
	o, err := ResolveOccurrence(r, ms("2026-10-03T12:00:00Z"))
	if err != nil || o.OccurrenceAt != "2026-10-02T09:00:00.000Z" || o.NextScheduledAt != "2026-10-09T09:00:00.000Z" {
		t.Fatalf("cron occurrence = %+v, %v", o, err)
	}
	if _, err := CreateCron("n", "p", map[string]any{"expression": "0 0 31 2 *", "time_zone": "UTC"}, now, "t"); codeOf(err) != CodeTimeOutOfRange {
		t.Fatalf("a never-matching cron must exhaust: %v", err)
	}
}

func TestRecordJSONRoundTripAndStrictDecode(t *testing.T) {
	r, _ := CreateWeekly("w", "p", map[string]any{"time": "09:00", "time_zone": "UTC", "weekdays": []any{1}}, ms("2026-09-28T00:00:00Z"), "t")
	if r.ID != "" {
		t.Fatal("bad clock must fail")
	}
	r, err := CreateWeekly("w", "p", map[string]any{"time": "09:00:00", "time_zone": "UTC", "weekdays": []any{1}}, ms("2026-09-28T00:00:00Z"), "t")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	var back ScheduleRecord
	if err := json.Unmarshal(b, &back); err != nil || back.Time != r.Time || back.Weekdays[0] != 1 {
		t.Fatalf("round trip = %+v, %v (%s)", back, err, b)
	}
	if err := json.Unmarshal([]byte(`{"id":"a","kind":"at","prompt":"p","scheduledAt":"2026-10-01T00:00:00.000Z"}`), &back); err == nil {
		t.Fatal("a Host record without title must be rejected")
	}
	legacy, err := decodeLegacyRecord(map[string]any{"id": "a", "kind": "at", "prompt": "p", "scheduledAt": "2026-10-01T00:00:00.000Z"})
	if err != nil || legacy.Title != "" {
		t.Fatalf("legacy record without title must decode: %v", err)
	}
}

func TestResolveUpdate(t *testing.T) {
	now := ms("2026-09-28T00:00:00Z")
	cur, _ := CreateDaily("d", "p", map[string]any{"time": "09:00:00", "time_zone": "UTC"}, now, "Old")
	exp := normalizeJSON(cur)
	title := "New"
	later := now + 3_600_000
	res := ResolveUpdate(cur, UpdateRequest{ID: "d", Expected: exp, Title: &title,
		Change: &TimingChange{Kind: KindDaily, Value: map[string]any{"time": "09:00:00.000", "time_zone": "UTC"}}}, later)
	if res.Record == nil || !res.Updated || res.Record.Title != "New" || res.Record.ScheduledAt != cur.ScheduledAt {
		t.Fatalf("equivalent timing must keep the target: %+v", res)
	}
	stale := cur
	stale.Prompt = "other"
	if res := ResolveUpdate(cur, UpdateRequest{ID: "d", Expected: normalizeJSON(stale), Title: &title}, later); res.Code != CodeConflict {
		t.Fatalf("stale expected must conflict: %+v", res)
	}
	res = ResolveUpdate(cur, UpdateRequest{ID: "d", Expected: exp, Change: &TimingChange{Kind: KindEvery, Value: 3600}}, later)
	if res.Record == nil || res.Record.Kind != KindEvery || res.Record.ScheduledAt != formatInstant(later+3_600_000) {
		t.Fatalf("kind change must re-anchor at now: %+v", res)
	}
}

func TestDeliveryHistoryAppendAndPage(t *testing.T) {
	task := Task{Record: ScheduleRecord{Prompt: "p"}}
	bounds := RetentionBounds{Days: 30, Records: 2}
	for i, at := range []string{"2026-09-01T00:00:00.000Z", "2026-09-02T00:00:00.000Z", "2026-09-03T00:00:00.000Z"} {
		task = appendDelivery(task, DeliveryReceipt{ScheduledAt: at, DeliveredAt: at, MessageID: string(rune('a' + i))}, bounds)
	}
	h := task.DeliveryHistory
	if len(h.Records) != 2 || h.Records[0].MessageID != "b" || !h.EarlierRecordsPruned || task.LastDelivery.MessageID != "c" {
		t.Fatalf("history = %+v", h)
	}
	page := historyPage(task, HistoryRequest{ID: "x", Limit: 1}, bounds)
	if len(page.Records) != 1 || page.Records[0].MessageID != "c" || page.NextBefore != "c" {
		t.Fatalf("page 1 = %+v", page)
	}
	page = historyPage(task, HistoryRequest{ID: "x", Limit: 1, Before: "c"}, bounds)
	if len(page.Records) != 1 || page.Records[0].MessageID != "b" || page.NextBefore != "" {
		t.Fatalf("page 2 = %+v", page)
	}
	if page := historyPage(task, HistoryRequest{ID: "x", Limit: 1, Before: "zz"}, bounds); page.Code != CodeCursorNotFound {
		t.Fatalf("unknown cursor = %+v", page)
	}
}
