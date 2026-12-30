package schedule

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	// Embedded IANA database: Windows hosts carry no system zoneinfo.
	_ "time/tzdata"
)

// Four-digit-year UTC range every committed target must stay inside.
var (
	minFourDigitYearMs = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	maxFourDigitYearMs = time.Date(9999, 12, 31, 23, 59, 59, 999_000_000, time.UTC).UnixMilli()
)

const instantLayout = "2006-01-02T15:04:05.000Z"

var (
	utcInstantRe   = regexp.MustCompile(`^\d{4}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d\.\d{3}Z$`)
	offsetInstant  = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,3}))?(Z|([+-])(\d{2}):(\d{2}))$`)
	localDateRe    = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})$`)
	localTimeRe    = regexp.MustCompile(`^(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,3}))?$`)
	localClockRe   = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d{1,3})?$`)
	ianaZoneRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+.-]*(?:/[A-Za-z0-9_+.-]+)+$`)
	errRealInstant = "The at value must be a real ISO calendar date and time."
)

// formatInstant renders epoch ms as a canonical RFC 3339 ms UTC instant.
func formatInstant(ms int64) string { return time.UnixMilli(ms).UTC().Format(instantLayout) }

// parseInstant parses a canonical instant (already validated).
func parseInstant(s string) int64 {
	t, err := time.Parse(instantLayout, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// decodeInstant validates one canonical four-digit-year UTC instant.
func decodeInstant(v any) (string, error) {
	s, ok := v.(string)
	if !ok || !utcInstantRe.MatchString(s) || strings.HasPrefix(s, "0000") {
		return "", logErr("scheduledAt must be a canonical four-digit-year RFC 3339 UTC instant")
	}
	t, err := time.Parse(instantLayout, s)
	if err != nil || t.Format(instantLayout) != s {
		return "", logErr("scheduledAt is not a real UTC calendar instant")
	}
	return s, nil
}

// calendar is exact local calendar fields.
type calendar struct{ year, month, day, hour, minute, second, ms int }

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func fractionMs(s string) int {
	if s == "" {
		return 0
	}
	for len(s) < 3 {
		s += "0"
	}
	return atoi(s)
}

// valid rejects fields that would normalize (Feb 30, 25:00, year 0).
func (c calendar) valid() bool {
	if c.year < 1 || c.month < 1 || c.month > 12 || c.hour > 23 || c.minute > 59 || c.second > 59 {
		return false
	}
	t := time.Date(c.year, time.Month(c.month), c.day, 0, 0, 0, 0, time.UTC)
	return t.Day() == c.day && int(t.Month()) == c.month
}

// utcEpoch treats the calendar fields as UTC.
func (c calendar) utcEpoch() int64 {
	return time.Date(c.year, time.Month(c.month), c.day, c.hour, c.minute, c.second, c.ms*1_000_000, time.UTC).UnixMilli()
}

// futureInstant requires a representable, strictly future target.
func futureInstant(epoch, now int64) (string, error) {
	if epoch < minFourDigitYearMs || epoch > maxFourDigitYearMs {
		return "", inputErr(CodeTimeOutOfRange, "The scheduled time must be representable as a four-digit-year RFC 3339 UTC instant.")
	}
	if epoch <= now {
		return "", inputErr(CodeNotFuture, "The scheduled time must be strictly in the future.")
	}
	return formatInstant(epoch), nil
}

// parseOffsetInstant parses a strict RFC 3339 instant with an explicit
// Z or numeric offset.
func parseOffsetInstant(value string) (int64, error) {
	m := offsetInstant.FindStringSubmatch(value)
	if m == nil {
		return 0, inputErr(CodeInvalidRule, "at must use YYYY-MM-DDTHH:mm:ss with optional 1-3 digit fractional seconds and an explicit Z or numeric offset.")
	}
	c := calendar{atoi(m[1]), atoi(m[2]), atoi(m[3]), atoi(m[4]), atoi(m[5]), atoi(m[6]), fractionMs(m[7])}
	if !c.valid() {
		return 0, inputErr(CodeInvalidRule, errRealInstant)
	}
	local := c.utcEpoch()
	if m[8] == "Z" {
		return local, nil
	}
	oh, om := atoi(m[10]), atoi(m[11])
	if oh > 23 || om > 59 || (m[9] == "-" && oh == 0 && om == 0) {
		return 0, inputErr(CodeInvalidRule, "The at numeric offset is invalid.")
	}
	dir := int64(1)
	if m[9] == "-" {
		dir = -1
	}
	return local - dir*int64(oh*60+om)*60_000, nil
}

// loadZone validates a raw zone selector. dsh canonicalizes aliases via
// Intl; Go keeps the given spelling once it loads (known deviation).
func loadZone(value string) (*time.Location, error) {
	if value == "" || strings.TrimSpace(value) != value || (value != "UTC" && !ianaZoneRe.MatchString(value)) {
		return nil, inputErr(CodeInvalidTimeZone, "time_zone must be UTC or a valid IANA Area/Location name.")
	}
	loc, err := time.LoadLocation(value)
	if err != nil {
		return nil, inputErr(CodeInvalidTimeZone, "time_zone must be UTC or a valid IANA Area/Location name.")
	}
	return loc, nil
}

// canonicalizeTimeZone validates a zone and returns its stored spelling.
func canonicalizeTimeZone(value string) (string, error) {
	if _, err := loadZone(value); err != nil {
		return "", err
	}
	return value, nil
}

// mustZone loads an already-validated zone (UTC fallback).
func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

// localInstant resolves a local wall-clock time to the EARLIER instant
// of an overlap; a time the zone skips (gap) returns ok=false.
func localInstant(c calendar, loc *time.Location) (int64, bool) {
	guess := c.utcEpoch()
	offsets := map[int]bool{}
	for _, d := range []int64{-48, -24, -12, 0, 12, 24, 48} {
		_, off := time.UnixMilli(guess + d*3_600_000).In(loc).Zone()
		offsets[off] = true
	}
	best, found := int64(0), false
	for off := range offsets {
		cand := guess - int64(off)*1000
		t := time.UnixMilli(cand).In(loc)
		if t.Year() == c.year && int(t.Month()) == c.month && t.Day() == c.day &&
			t.Hour() == c.hour && t.Minute() == c.minute && t.Second() == c.second && t.Nanosecond()/1_000_000 == c.ms {
			if !found || cand < best {
				best, found = cand, true
			}
		}
	}
	return best, found
}

// date is a local calendar date.
type date struct{ y, m, d int }

func (d date) t() time.Time       { return time.Date(d.y, time.Month(d.m), d.d, 12, 0, 0, 0, time.UTC) }
func dateOf(t time.Time) date     { return date{t.Year(), int(t.Month()), t.Day()} }
func (d date) addDays(n int) date { return dateOf(d.t().AddDate(0, 0, n)) }
func (d date) cmp(o date) int     { return d.t().Compare(o.t()) }
func (d date) isoWeekday() int {
	w := int(d.t().Weekday())
	if w == 0 {
		return 7
	}
	return w
}
func localDate(epoch int64, loc *time.Location) date { return dateOf(time.UnixMilli(epoch).In(loc)) }

// clock is a local time of day.
type clock struct{ h, m, s, ms int }

func (k clock) on(d date) calendar { return calendar{d.y, d.m, d.d, k.h, k.m, k.s, k.ms} }
func (k clock) less(o clock) bool {
	return k.h*3_600_000+k.m*60_000+k.s*1000+k.ms < o.h*3_600_000+o.m*60_000+o.s*1000+o.ms
}

// parseClock parses a strict HH:mm:ss[.f] time.
func parseClock(value, selector string) (clock, error) {
	if !localClockRe.MatchString(value) {
		return clock{}, inputErr(CodeInvalidRule, selector+".time must use HH:mm:ss with optional 1-3 fractional digits, without leap seconds or 24:00.")
	}
	m := localTimeRe.FindStringSubmatch(value)
	return clock{atoi(m[1]), atoi(m[2]), atoi(m[3]), fractionMs(m[4])}, nil
}

// String renders HH:mm:ss.SSS.
func (k clock) String() string {
	return pad2(k.h) + ":" + pad2(k.m) + ":" + pad2(k.s) + "." + pad3(k.ms)
}

func pad2(n int) string {
	s := strconv.Itoa(n)
	if len(s) < 2 {
		s = "0" + s
	}
	return s
}
func pad3(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}
