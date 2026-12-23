package widgets

import (
	"slices"
	"sort"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"
)

const (
	// Hard limits keep malformed or unbounded RRULEs from monopolizing a widget refresh.
	maxRecurrenceSteps = 200000
	// Longer sub-daily intervals can never repeat inside the widget's window.
	maxRecurrenceSpan = 10 * 366 * 24 * time.Hour
)

type civilDate struct {
	year  int
	month time.Month
	day   int
}

func (d civilDate) before(other civilDate) bool {
	if d.year != other.year {
		return d.year < other.year
	}
	if d.month != other.month {
		return d.month < other.month
	}
	return d.day < other.day
}

func (d civilDate) equal(other civilDate) bool {
	return d.year == other.year && d.month == other.month && d.day == other.day
}

func expandRecurringEvent(event *ics.VEvent, rule *ics.RecurrenceRule, summary, location string, timing eventTiming, exdates, rdates []time.Time, now, until time.Time, maxEvents int) []CalendarEvent {
	subDaily := subDailyUnit(rule.Freq)
	if subDaily == 0 && !supportedFrequency(rule.Freq) {
		return singleCalendarEvent(summary, location, timing, now)
	}
	start := timing.start
	startDate := dateOf(start)
	loc := start.Location()
	untilLimit, hasUntil := ruleUntil(event, rule, loc)
	if hasUntil && start.After(untilLimit) {
		return nil
	}

	interval := rule.Interval
	if interval <= 0 {
		interval = 1
	}
	wkst := time.Monday
	if rule.Wkst != "" {
		if wd, ok := timeWeekday(rule.Wkst); ok {
			wkst = wd
		}
	}
	anchorWeek := weekStartDate(startDate, wkst)
	untilDate := dateOf(until.In(loc))

	results := make([]CalendarEvent, 0, maxEvents)
	generated := 0
	stepsLeft := maxRecurrenceSteps
	if subDaily > 0 {
		for _, candidate := range subDailyStarts(rule, timing, subDaily, interval, exdates, now, until, untilLimit, hasUntil, maxEvents) {
			if occurrence, ok := timing.occurrence(summary, location, candidate, now); ok {
				results = append(results, occurrence)
			}
		}
		stepsLeft = 0
	}
generate:
	for period := 0; stepsLeft > 0; period++ {
		stepsLeft--
		dates, more := recurrencePeriodDates(rule, startDate, anchorWeek, period, interval, untilDate)
		if !more {
			break
		}
		for _, d := range dates {
			if stepsLeft <= 0 {
				break generate
			}
			stepsLeft--
			candidate := time.Date(d.year, d.month, d.day, start.Hour(), start.Minute(), start.Second(), start.Nanosecond(), loc)
			if candidate.Before(start) {
				continue
			}
			if hasUntil && candidate.After(untilLimit) {
				break generate
			}
			if candidate.After(until) {
				break generate
			}
			if rule.Count > 0 {
				if generated >= rule.Count {
					break generate
				}
				generated++
			}
			if isExcludedDate(candidate, exdates) {
				continue
			}
			occurrence, ok := timing.occurrence(summary, location, candidate, now)
			if !ok {
				continue
			}
			results = append(results, occurrence)
		}
	}

	// RDATE adds explicit occurrence starts alongside the RRULE expansion.
	for _, rdate := range rdates {
		candidate := rdate
		if timing.allDay {
			d := dateOf(candidate)
			candidate = time.Date(d.year, d.month, d.day, start.Hour(), start.Minute(), start.Second(), start.Nanosecond(), loc)
		}
		if candidate.After(until) || (hasUntil && candidate.After(untilLimit)) || isExcludedDate(candidate, exdates) {
			continue
		}
		if containsTime(results, candidate) {
			continue
		}
		occurrence, ok := timing.occurrence(summary, location, candidate, now)
		if !ok {
			continue
		}
		results = append(results, occurrence)
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].Start.Before(results[j].Start) })
	if len(results) > maxEvents {
		results = results[:maxEvents]
	}
	return results
}

// subDailyUnit returns the step length for frequencies that repeat within a
// day, or zero for every other frequency.
func subDailyUnit(freq ics.Frequency) time.Duration {
	switch freq {
	case ics.FrequencyHourly:
		return time.Hour
	case ics.FrequencyMinutely:
		return time.Minute
	default:
		return 0
	}
}

// subDailyStarts returns up to maxEvents occurrence starts of an HOURLY or
// MINUTELY rule that are not over yet. The BY* fields only filter here.
func subDailyStarts(rule *ics.RecurrenceRule, timing eventTiming, unit time.Duration, interval int, exdates []time.Time, now, until, untilLimit time.Time, hasUntil bool, maxEvents int) []time.Time {
	if timing.allDay || int64(interval) > int64(maxRecurrenceSpan/unit) {
		return []time.Time{timing.start}
	}
	step := time.Duration(interval) * unit
	matches := func(candidate time.Time) bool {
		d := dateOf(candidate)
		return matchesMonth(d, rule.ByMonth) && matchesMonthDay(d, rule.ByMonthDay) && matchesByDay(d, rule.ByDay) &&
			matchesValue(candidate.Hour(), rule.ByHour) && matchesValue(candidate.Minute(), rule.ByMinute)
	}

	// Jump straight to the first occurrence that can still be running, unless
	// COUNT makes the filtered occurrences before it significant.
	filtered := len(rule.ByMonth)+len(rule.ByMonthDay)+len(rule.ByDay)+len(rule.ByHour)+len(rule.ByMinute) > 0
	var first int64
	if elapsed := now.Sub(timing.start) - timing.duration; elapsed > 0 && (rule.Count == 0 || !filtered) {
		first = int64(elapsed / step)
	}
	generated := first
	var starts []time.Time
	for steps := int64(0); steps < maxRecurrenceSteps && len(starts) < maxEvents; steps++ {
		candidate := timing.start.Add(time.Duration(first+steps) * step)
		if candidate.After(until) || (hasUntil && candidate.After(untilLimit)) {
			break
		}
		if !matches(candidate) {
			continue
		}
		if rule.Count > 0 {
			if generated >= int64(rule.Count) {
				break
			}
			generated++
		}
		if isExcludedDate(candidate, exdates) || timing.occurrenceEnd(candidate).Before(now) {
			continue
		}
		starts = append(starts, candidate)
	}
	return starts
}

func supportedFrequency(freq ics.Frequency) bool {
	switch freq {
	case ics.FrequencyDaily, ics.FrequencyWeekly, ics.FrequencyMonthly, ics.FrequencyYearly:
		return true
	default:
		return false
	}
}

func ruleUntil(event *ics.VEvent, rule *ics.RecurrenceRule, loc *time.Location) (time.Time, bool) {
	if prop := event.GetProperty(ics.ComponentPropertyRrule); prop != nil {
		for _, part := range strings.Split(prop.Value, ";") {
			kv := strings.SplitN(part, "=", 2)
			if len(kv) != 2 || !strings.EqualFold(strings.TrimSpace(kv[0]), "UNTIL") {
				continue
			}
			raw := strings.TrimSpace(kv[1])
			if raw == "" {
				break
			}
			if t, err := time.Parse("20060102T150405Z", raw); err == nil {
				return t, true
			}
			if t, err := time.Parse("20060102", raw); err == nil {
				return endOfLocalDay(t.Year(), t.Month(), t.Day(), loc), true
			}
			if t, err := time.Parse("20060102Z", raw); err == nil {
				return endOfLocalDay(t.Year(), t.Month(), t.Day(), loc), true
			}
			if t, err := time.ParseInLocation("20060102T150405", raw, loc); err == nil {
				return t, true
			}
			break
		}
	}
	if rule.Until.IsZero() {
		return time.Time{}, false
	}
	if rule.UntilDateOnly {
		return endOfLocalDay(rule.Until.Year(), rule.Until.Month(), rule.Until.Day(), loc), true
	}
	return rule.Until, true
}

func endOfLocalDay(year int, month time.Month, day int, loc *time.Location) time.Time {
	return time.Date(year, month, day, 23, 59, 59, 999999999, loc)
}

func isExcludedDate(candidate time.Time, exdates []time.Time) bool {
	for _, excluded := range exdates {
		if candidate.Equal(excluded) {
			return true
		}
	}
	return false
}

func isDateOnlyProperty(property *ics.IANAProperty) bool {
	if property == nil {
		return false
	}
	for key, values := range property.ICalParameters {
		if !strings.EqualFold(key, "VALUE") {
			continue
		}
		for _, value := range values {
			if strings.EqualFold(value, "DATE") {
				return true
			}
		}
	}
	return len(strings.TrimSpace(property.Value)) == 8
}

// recurrencePeriodDates returns the candidate dates for one recurrence period.
// The bool result is false once the period is certainly beyond the configured window.
func recurrencePeriodDates(rule *ics.RecurrenceRule, startDate, anchorWeek civilDate, period, interval int, untilDate civilDate) ([]civilDate, bool) {
	step, ok := recurrenceStep(period, interval)
	if !ok {
		return nil, false
	}
	switch rule.Freq {
	case ics.FrequencyDaily:
		if period > 0 {
			maxDays := civilDayNumber(untilDate) - civilDayNumber(startDate)
			if maxDays < 0 || int64(step) > maxDays {
				return nil, false
			}
		}
		d := addDays(startDate, step)
		if !matchesMonth(d, rule.ByMonth) || !matchesMonthDay(d, rule.ByMonthDay) || !matchesByDay(d, rule.ByDay) {
			return nil, true
		}
		return applyBySetPos([]civilDate{d}, rule.BySetPos), true
	case ics.FrequencyWeekly:
		var ws civilDate
		if period > 0 {
			maxDays := civilDayNumber(untilDate) - civilDayNumber(anchorWeek)
			if maxDays < 0 || int64(step) > maxDays/7 {
				return nil, false
			}
		}
		if step > maxInt()/7 {
			return nil, false
		}
		ws = addDays(anchorWeek, step*7)
		byDay := rule.ByDay
		if len(byDay) == 0 {
			byDay = []ics.WeekdayNum{{Day: weekdayICS(startDate.weekday())}}
		}
		wkst := anchorWeek.weekday()
		seen := make(map[int]bool)
		dates := make([]civilDate, 0, len(byDay))
		for _, b := range byDay {
			wd, ok := timeWeekday(b.Day)
			if !ok {
				continue
			}
			offset := (int(wd) - int(wkst) + 7) % 7
			if seen[offset] {
				continue
			}
			seen[offset] = true
			d := addDays(ws, offset)
			if !matchesMonth(d, rule.ByMonth) || !matchesMonthDay(d, rule.ByMonthDay) {
				continue
			}
			dates = append(dates, d)
		}
		sortCivilDates(dates)
		return applyBySetPos(dates, rule.BySetPos), true
	case ics.FrequencyMonthly:
		year, month, ok := addMonths(startDate.year, startDate.month, step, untilDate)
		if !ok {
			return nil, false
		}
		if len(rule.ByMonth) > 0 && !matchesMonth(civilDate{year: year, month: month, day: 1}, rule.ByMonth) {
			return nil, true
		}
		return applyBySetPos(monthlyCandidateDates(year, month, startDate.day, rule), rule.BySetPos), true
	case ics.FrequencyYearly:
		if step > maxInt()-startDate.year {
			return nil, false
		}
		year := startDate.year + step
		if period > 0 && year > untilDate.year {
			return nil, false
		}
		return applyBySetPos(yearlyCandidateDates(year, startDate, rule), rule.BySetPos), true
	default:
		return nil, false
	}
}

func recurrenceStep(period, interval int) (int, bool) {
	if period == 0 {
		return 0, true
	}
	if interval <= 0 {
		interval = 1
	}
	if period > maxInt()/interval {
		return 0, false
	}
	return period * interval, true
}

func maxInt() int {
	return int(^uint(0) >> 1)
}

func addMonths(year int, month time.Month, step int, untilDate civilDate) (int, time.Month, bool) {
	startTotal := year*12 + int(month-1)
	if step > maxInt()-startTotal {
		return 0, 0, false
	}
	total := startTotal + step
	y := total / 12
	m := time.Month(total%12 + 1)
	if y > untilDate.year || (y == untilDate.year && int(m) > int(untilDate.month)) {
		return 0, 0, false
	}
	return y, m, true
}

func monthlyCandidateDates(year int, month time.Month, defaultDay int, rule *ics.RecurrenceRule) []civilDate {
	daySet := map[int]bool{}
	hasMonthDay := len(rule.ByMonthDay) > 0
	hasByDay := len(rule.ByDay) > 0
	dim := daysInMonth(year, month)
	if hasMonthDay {
		for _, value := range rule.ByMonthDay {
			if d := resolveMonthDay(year, month, value); d > 0 {
				daySet[d] = true
			}
		}
	} else if !hasByDay {
		if defaultDay >= 1 && defaultDay <= dim {
			daySet[defaultDay] = true
		}
	}
	if hasByDay {
		byDaySet := monthByDaySet(year, month, rule.ByDay)
		if hasMonthDay {
			for day := range daySet {
				if !byDaySet[day] {
					delete(daySet, day)
				}
			}
		} else {
			daySet = byDaySet
		}
	}
	dates := make([]civilDate, 0, len(daySet))
	for day := range daySet {
		dates = append(dates, civilDate{year: year, month: month, day: day})
	}
	sortCivilDates(dates)
	return dates
}

func yearlyCandidateDates(year int, startDate civilDate, rule *ics.RecurrenceRule) []civilDate {
	byMonth := uniqueValidMonths(rule.ByMonth)
	if len(byMonth) > 0 {
		var dates []civilDate
		for _, month := range byMonth {
			dates = append(dates, monthlyCandidateDates(year, time.Month(month), startDate.day, rule)...)
		}
		sortCivilDates(dates)
		return dedupeCivilDates(dates)
	}
	if len(rule.ByDay) > 0 && len(rule.ByMonthDay) == 0 {
		return yearByDayDates(year, rule.ByDay)
	}
	if len(rule.ByMonthDay) > 0 {
		// Without BYMONTH, BYMONTHDAY selects that day in every month.
		var dates []civilDate
		for month := time.January; month <= time.December; month++ {
			dates = append(dates, monthlyCandidateDates(year, month, startDate.day, rule)...)
		}
		return dates
	}
	return monthlyCandidateDates(year, startDate.month, startDate.day, rule)
}

func monthByDaySet(year int, month time.Month, byDays []ics.WeekdayNum) map[int]bool {
	set := map[int]bool{}
	dim := daysInMonth(year, month)
	for _, b := range byDays {
		wd, ok := timeWeekday(b.Day)
		if !ok {
			continue
		}
		var matching []int
		for day := 1; day <= dim; day++ {
			if dateWeekday(year, month, day) == wd {
				matching = append(matching, day)
			}
		}
		if b.OrdWeek == 0 {
			for _, day := range matching {
				set[day] = true
			}
			continue
		}
		idx := -1
		if b.OrdWeek > 0 {
			idx = b.OrdWeek - 1
		} else {
			idx = len(matching) + b.OrdWeek
		}
		if idx >= 0 && idx < len(matching) {
			set[matching[idx]] = true
		}
	}
	return set
}

func yearByDayDates(year int, byDays []ics.WeekdayNum) []civilDate {
	set := map[civilDate]bool{}
	start := civilDate{year: year, month: time.January, day: 1}
	for _, b := range byDays {
		wd, ok := timeWeekday(b.Day)
		if !ok {
			continue
		}
		var matching []civilDate
		for d := start; d.year == year; d = addDays(d, 1) {
			if d.weekday() == wd {
				matching = append(matching, d)
			}
		}
		if b.OrdWeek == 0 {
			for _, d := range matching {
				set[d] = true
			}
			continue
		}
		idx := -1
		if b.OrdWeek > 0 {
			idx = b.OrdWeek - 1
		} else {
			idx = len(matching) + b.OrdWeek
		}
		if idx >= 0 && idx < len(matching) {
			set[matching[idx]] = true
		}
	}
	dates := make([]civilDate, 0, len(set))
	for d := range set {
		dates = append(dates, d)
	}
	sortCivilDates(dates)
	return dates
}

func uniqueValidMonths(values []int) []int {
	seen := map[int]bool{}
	months := make([]int, 0, len(values))
	for _, value := range values {
		if value < 1 || value > 12 || seen[value] {
			continue
		}
		seen[value] = true
		months = append(months, value)
	}
	sort.Ints(months)
	return months
}

func matchesMonth(d civilDate, months []int) bool {
	if len(months) == 0 {
		return true
	}
	for _, month := range months {
		if int(d.month) == month {
			return true
		}
	}
	return false
}

func matchesValue(value int, allowed []int) bool {
	return len(allowed) == 0 || slices.Contains(allowed, value)
}

func matchesMonthDay(d civilDate, monthDays []int) bool {
	if len(monthDays) == 0 {
		return true
	}
	dim := daysInMonth(d.year, d.month)
	for _, value := range monthDays {
		if value > 0 && value == d.day {
			return true
		}
		if value < 0 && dim+1+value == d.day {
			return true
		}
	}
	return false
}

func matchesByDay(d civilDate, byDays []ics.WeekdayNum) bool {
	if len(byDays) == 0 {
		return true
	}
	wd := d.weekday()
	for _, b := range byDays {
		if target, ok := timeWeekday(b.Day); ok && target == wd {
			return true
		}
	}
	return false
}

func resolveMonthDay(year int, month time.Month, value int) int {
	if value == 0 {
		return 0
	}
	dim := daysInMonth(year, month)
	if value > 0 {
		if value <= dim {
			return value
		}
		return 0
	}
	day := dim + 1 + value
	if day >= 1 && day <= dim {
		return day
	}
	return 0
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func dateOf(t time.Time) civilDate {
	return civilDate{year: t.Year(), month: t.Month(), day: t.Day()}
}

func (d civilDate) weekday() time.Weekday {
	return dateWeekday(d.year, d.month, d.day)
}

func dateWeekday(year int, month time.Month, day int) time.Weekday {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday()
}

func addDays(d civilDate, days int) civilDate {
	t := time.Date(d.year, d.month, d.day, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days)
	return dateOf(t)
}

func weekStartDate(d civilDate, wkst time.Weekday) civilDate {
	offset := (int(d.weekday()) - int(wkst) + 7) % 7
	return addDays(d, -offset)
}

func civilDayNumber(d civilDate) int64 {
	y := int64(d.year)
	m := int64(d.month)
	if m <= 2 {
		y--
	}
	era := y / 400
	if y < 0 {
		era = (y - 399) / 400
	}
	yoe := y - era*400
	mp := m
	if m > 2 {
		mp -= 3
	} else {
		mp += 9
	}
	doy := (153*mp+2)/5 + int64(d.day) - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

func timeWeekday(day ics.Weekday) (time.Weekday, bool) {
	switch day {
	case ics.WeekdaySunday:
		return time.Sunday, true
	case ics.WeekdayMonday:
		return time.Monday, true
	case ics.WeekdayTuesday:
		return time.Tuesday, true
	case ics.WeekdayWednesday:
		return time.Wednesday, true
	case ics.WeekdayThursday:
		return time.Thursday, true
	case ics.WeekdayFriday:
		return time.Friday, true
	case ics.WeekdaySaturday:
		return time.Saturday, true
	default:
		return 0, false
	}
}

func weekdayICS(day time.Weekday) ics.Weekday {
	switch day {
	case time.Sunday:
		return ics.WeekdaySunday
	case time.Monday:
		return ics.WeekdayMonday
	case time.Tuesday:
		return ics.WeekdayTuesday
	case time.Wednesday:
		return ics.WeekdayWednesday
	case time.Thursday:
		return ics.WeekdayThursday
	case time.Friday:
		return ics.WeekdayFriday
	default:
		return ics.WeekdaySaturday
	}
}

func applyBySetPos(dates []civilDate, positions []int) []civilDate {
	if len(positions) == 0 || len(dates) == 0 {
		return dates
	}
	sortCivilDates(dates)
	out := make([]civilDate, 0, len(positions))
	seen := make(map[civilDate]bool, len(positions))
	for _, position := range positions {
		index := -1
		if position > 0 {
			index = position - 1
		} else if position < 0 {
			index = len(dates) + position
		}
		if index < 0 || index >= len(dates) || seen[dates[index]] {
			continue
		}
		seen[dates[index]] = true
		out = append(out, dates[index])
	}
	sortCivilDates(out)
	return out
}

func sortCivilDates(dates []civilDate) {
	sort.Slice(dates, func(i, j int) bool { return dates[i].before(dates[j]) })
}

func dedupeCivilDates(dates []civilDate) []civilDate {
	if len(dates) < 2 {
		return dates
	}
	out := dates[:1]
	for _, d := range dates[1:] {
		if !out[len(out)-1].equal(d) {
			out = append(out, d)
		}
	}
	return out
}
