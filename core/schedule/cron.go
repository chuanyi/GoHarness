package schedule

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cronSearchHorizonYears bounds the cron date walk: the Gregorian leap
// year / weekday alignment repeats every 400 years, so a rule matching
// any date matches within it (dsh CRON_SEARCH_HORIZON_YEARS).
const cronSearchHorizonYears = 400

type cronFieldSpec struct {
	name                   string
	min, max, canonicalMax int
}

var cronFields = [5]cronFieldSpec{
	{"minute", 0, 59, 59},
	{"hour", 0, 23, 23},
	{"day-of-month", 1, 31, 31},
	{"month", 1, 12, 12},
	{"day-of-week", 0, 7, 6},
}

type cronField struct {
	values    []int
	canonical string
	star      bool
}

// parsedCron is one parsed five-field Vixie rule.
type parsedCron struct {
	expression              string
	minutes, hours          []int
	daysOfMonth, months     []int
	daysOfWeek              []int
	dayOfMonthStar, dowStar bool
}

var (
	cronStarStepRe = regexp.MustCompile(`^\*/(\d+)$`)
	cronElementRe  = regexp.MustCompile(`^(\d+)(?:-(\d+))?(?:/(\d+))?$`)
	whitespaceRe   = regexp.MustCompile(`\s+`)
)

func invalidCronField(spec cronFieldSpec, element string) error {
	q, _ := jsonQuote(element)
	return inputErr(CodeInvalidRule, fmt.Sprintf("cron.expression %s field element %s must be *, a value, a-b, */n, a-b/n, or a comma-separated list of those.", spec.name, q))
}

func cronValue(text string, spec cronFieldSpec) (int, error) {
	v, err := strconv.Atoi(text)
	if err != nil || v < spec.min || v > spec.max {
		return 0, inputErr(CodeInvalidRule, fmt.Sprintf("cron.expression %s field value %s is outside %d-%d.", spec.name, text, spec.min, spec.max))
	}
	return v, nil
}

func cronStep(text string, spec cronFieldSpec) (int, error) {
	v, err := strconv.Atoi(text)
	if err != nil || v < 1 {
		return 0, inputErr(CodeInvalidRule, fmt.Sprintf("cron.expression %s field step must be a positive integer.", spec.name))
	}
	return v, nil
}

// fold maps Sunday 7 onto 0 for the weekday field.
func (spec cronFieldSpec) fold(v int) int {
	if spec.canonicalMax != spec.max && v == spec.max {
		return spec.min
	}
	return v
}

func sortedSet(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func cronFieldValues(raw string, spec cronFieldSpec) ([]int, error) {
	matched := map[int]bool{}
	for _, el := range strings.Split(raw, ",") {
		if el == "" {
			return nil, inputErr(CodeInvalidRule, fmt.Sprintf("cron.expression %s field must not contain an empty list element.", spec.name))
		}
		if el == "*" {
			for v := spec.min; v <= spec.max; v++ {
				matched[v] = true
			}
			continue
		}
		if strings.HasPrefix(el, "*") {
			m := cronStarStepRe.FindStringSubmatch(el)
			if m == nil {
				return nil, invalidCronField(spec, el)
			}
			step, err := cronStep(m[1], spec)
			if err != nil {
				return nil, err
			}
			for v := spec.min; v <= spec.max; v += step {
				matched[v] = true
			}
			continue
		}
		m := cronElementRe.FindStringSubmatch(el)
		if m == nil {
			return nil, invalidCronField(spec, el)
		}
		start, err := cronValue(m[1], spec)
		if err != nil {
			return nil, err
		}
		if m[2] == "" {
			if m[3] != "" {
				return nil, invalidCronField(spec, el)
			}
			matched[start] = true
			continue
		}
		last, err := cronValue(m[2], spec)
		if err != nil {
			return nil, err
		}
		if start > last {
			return nil, inputErr(CodeInvalidRule, fmt.Sprintf("cron.expression %s field range %d-%d is inverted.", spec.name, start, last))
		}
		step := 1
		if m[3] != "" {
			if step, err = cronStep(m[3], spec); err != nil {
				return nil, err
			}
		}
		for v := start; v <= last; v += step {
			matched[v] = true
		}
	}
	values := map[int]bool{}
	for v := range matched {
		values[spec.fold(v)] = true
	}
	return sortedSet(values), nil
}

// encodeCronField spells a value set as the shortest equivalent list.
func encodeCronField(values []int) string {
	if len(values) == 1 {
		return strconv.Itoa(values[0])
	}
	first, last := values[0], values[len(values)-1]
	step := values[1] - first
	uniform := true
	for i := 2; i < len(values); i++ {
		if values[i]-values[i-1] != step {
			uniform = false
			break
		}
	}
	if uniform {
		if step == 1 {
			return fmt.Sprintf("%d-%d", first, last)
		}
		return fmt.Sprintf("%d-%d/%d", first, last, step)
	}
	var parts []string
	runStart := first
	for i := 1; i < len(values); i++ {
		if values[i] == values[i-1]+1 {
			continue
		}
		prev := values[i-1]
		if runStart == prev {
			parts = append(parts, strconv.Itoa(runStart))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", runStart, prev))
		}
		runStart = values[i]
	}
	if runStart == last {
		parts = append(parts, strconv.Itoa(runStart))
	} else {
		parts = append(parts, fmt.Sprintf("%d-%d", runStart, last))
	}
	return strings.Join(parts, ",")
}

func starWalk(spec cronFieldSpec, step int) []int {
	set := map[int]bool{}
	for v := spec.min; v <= spec.max; v += step {
		set[spec.fold(v)] = true
	}
	return sortedSet(set)
}

// encodeStarCronField keeps a `*`-led spelling so the Vixie star flag
// survives canonicalization.
func encodeStarCronField(values []int, spec cronFieldSpec) string {
	if len(values) == spec.canonicalMax-spec.min+1 {
		return "*"
	}
	present := map[int]bool{}
	for _, v := range values {
		present[v] = true
	}
	bestStep, bestLen := 0, 0
	var best []int
	for step := 1; step <= spec.max-spec.min+1; step++ {
		walk := starWalk(spec, step)
		all := true
		for _, v := range walk {
			if !present[v] {
				all = false
				break
			}
		}
		if all && len(walk) > bestLen {
			bestStep, bestLen, best = step, len(walk), walk
		}
	}
	walked := map[int]bool{}
	for _, v := range best {
		walked[v] = true
	}
	var remaining []int
	for _, v := range values {
		if !walked[v] {
			remaining = append(remaining, v)
		}
	}
	text := fmt.Sprintf("*/%d", bestStep)
	if len(remaining) == 0 {
		return text
	}
	return text + "," + encodeCronField(remaining)
}

func parseCronField(raw string, spec cronFieldSpec) (cronField, error) {
	values, err := cronFieldValues(raw, spec)
	if err != nil {
		return cronField{}, err
	}
	star := strings.HasPrefix(raw, "*")
	f := cronField{values: values, star: star}
	if star {
		f.canonical = encodeStarCronField(values, spec)
	} else {
		f.canonical = encodeCronField(values)
	}
	return f, nil
}

// parseCronExpression parses and canonicalizes one strict expression.
func parseCronExpression(expression string) (parsedCron, error) {
	if expression == "" || strings.TrimSpace(expression) != expression {
		return parsedCron{}, inputErr(CodeInvalidRule, "cron.expression must be a non-empty trimmed string.")
	}
	raw := whitespaceRe.Split(expression, -1)
	if len(raw) != 5 {
		return parsedCron{}, inputErr(CodeInvalidRule, "cron.expression must contain exactly five whitespace-separated fields: minute hour day-of-month month day-of-week.")
	}
	var fs [5]cronField
	canon := make([]string, 5)
	for i := range raw {
		f, err := parseCronField(raw[i], cronFields[i])
		if err != nil {
			return parsedCron{}, err
		}
		fs[i] = f
		canon[i] = f.canonical
	}
	return parsedCron{
		expression: strings.Join(canon, " "),
		minutes:    fs[0].values, hours: fs[1].values,
		daysOfMonth: fs[2].values, months: fs[3].values, daysOfWeek: fs[4].values,
		dayOfMonthStar: fs[2].star, dowStar: fs[4].star,
	}, nil
}

// CanonicalizeCronExpression canonicalizes one strict expression.
func CanonicalizeCronExpression(expression string) (string, error) {
	p, err := parseCronExpression(expression)
	return p.expression, err
}

func toSet(values []int) map[int]bool {
	m := make(map[int]bool, len(values))
	for _, v := range values {
		m[v] = true
	}
	return m
}

// dateMatch builds the Vixie day predicate: both day fields restricted
// → either suffices; otherwise both must match (a bare `*` always does).
func (p parsedCron) dateMatch() func(date) bool {
	months, dom, dow := toSet(p.months), toSet(p.daysOfMonth), toSet(p.daysOfWeek)
	both := !p.dayOfMonthStar && !p.dowStar
	return func(d date) bool {
		if !months[d.m] {
			return false
		}
		a, b := dom[d.d], dow[d.isoWeekday()%7]
		if both {
			return a || b
		}
		return a && b
	}
}

// times lists the rule's local times of day ascending.
func (p parsedCron) times() []clock {
	out := make([]clock, 0, len(p.hours)*len(p.minutes))
	for _, h := range p.hours {
		for _, m := range p.minutes {
			out = append(out, clock{h: h, m: m})
		}
	}
	return out
}

func nextMonthStart(d date) date {
	return dateOf(time.Date(d.y, time.Month(d.m)+1, 1, 12, 0, 0, 0, time.UTC))
}
func prevMonthEnd(d date) date {
	return dateOf(time.Date(d.y, time.Month(d.m), 0, 12, 0, 0, 0, time.UTC))
}

// nextCronTarget finds the first strictly future occurrence after floor.
func nextCronTarget(p parsedCron, loc *time.Location, floor int64) (string, bool) {
	times, matches, months := p.times(), p.dateMatch(), toSet(p.months)
	first := localDate(floor, loc)
	ft := time.UnixMilli(floor).In(loc)
	floorClock := clock{ft.Hour(), ft.Minute(), ft.Second(), ft.Nanosecond() / 1_000_000}
	ceiling := localDate(maxFourDigitYearMs, time.UTC).addDays(1)
	horizon := dateOf(first.t().AddDate(cronSearchHorizonYears, 0, 0))
	last := ceiling
	if horizon.cmp(ceiling) < 0 {
		last = horizon
	}
	for d := first; d.cmp(last) <= 0; {
		if !months[d.m] {
			d = nextMonthStart(d)
			continue
		}
		if matches(d) {
			for _, k := range times {
				if d == first && k.less(floorClock) {
					continue
				}
				target, ok := localInstant(k.on(d), loc)
				if !ok {
					continue
				}
				if target > maxFourDigitYearMs {
					return "", false
				}
				if target >= minFourDigitYearMs && target > floor {
					return formatInstant(target), true
				}
			}
		}
		d = d.addDays(1)
	}
	return "", false
}

// latestCronOccurrence finds the latest matching occurrence at or before
// the decision, never earlier than the committed target.
func latestCronOccurrence(p parsedCron, loc *time.Location, decision, saved int64) int64 {
	times, matches, months := p.times(), p.dateMatch(), toSet(p.months)
	d := localDate(decision, time.UTC).addDays(1)
	floorDate := localDate(minFourDigitYearMs, loc)
	horizon := dateOf(d.t().AddDate(-cronSearchHorizonYears, 0, 0))
	first := floorDate
	if horizon.cmp(floorDate) > 0 {
		first = horizon
	}
	for d.cmp(first) >= 0 {
		if !months[d.m] {
			d = prevMonthEnd(d)
			continue
		}
		if matches(d) {
			earliest, found := int64(0), false
			for _, k := range times {
				if t, ok := localInstant(k.on(d), loc); ok {
					earliest, found = t, true
					break
				}
			}
			if found && earliest > decision {
				d = d.addDays(-1)
				continue
			}
			for i := len(times) - 1; i >= 0; i-- {
				c, ok := localInstant(times[i].on(d), loc)
				if !ok || c > decision || c < minFourDigitYearMs {
					continue
				}
				if c < saved {
					return saved
				}
				return c
			}
		}
		d = d.addDays(-1)
	}
	return saved
}
