package widgets

import (
	"slices"
	"strings"
	"testing"
	"time"

	ics "github.com/arran4/golang-ical"
)

func parseTestCalendar(t *testing.T, lines ...string) *ics.Calendar {
	t.Helper()
	calendar, err := ics.ParseCalendar(strings.NewReader(strings.Join(lines, "\r\n")))
	if err != nil {
		t.Fatalf("parse test calendar: %v", err)
	}
	return calendar
}

func TestCalendarDailyRecurrenceFromPast(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	start := now.AddDate(0, 0, -30)
	end := start.Add(time.Hour)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:daily",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+end.Format("20060102T150405Z"),
		"RRULE:FREQ=DAILY",
		"SUMMARY:Daily standup",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 3, 20).Events
	if len(events) != 4 {
		t.Fatalf("expected 4 occurrences, got %d: %+v", len(events), events)
	}
	for i, event := range events {
		wantStart := now.AddDate(0, 0, i)
		if !event.Start.Equal(wantStart) {
			t.Fatalf("occurrence %d start = %v, want %v", i, event.Start, wantStart)
		}
		if !event.End.Equal(wantStart.Add(time.Hour)) {
			t.Fatalf("occurrence %d end = %v, want %v", i, event.End, wantStart.Add(time.Hour))
		}
		if event.Summary != "Daily standup" {
			t.Fatalf("occurrence %d summary = %q", i, event.Summary)
		}
	}
}

func TestCalendarWeeklyIntervalAndCount(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC) // Monday
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:weekly",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+start.Add(30*time.Minute).Format("20060102T150405Z"),
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE;COUNT=4",
		"SUMMARY:Classes",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	want := []time.Time{
		time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 7, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 19, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 21, 9, 0, 0, 0, time.UTC),
	}
	events := calendarData(calendar, now, 30, 10).Events
	if len(events) != len(want) {
		t.Fatalf("expected %d occurrences, got %d: %+v", len(want), len(events), events)
	}
	for i := range want {
		if !events[i].Start.Equal(want[i]) {
			t.Fatalf("occurrence %d start = %v, want %v", i, events[i].Start, want[i])
		}
		if !events[i].End.Equal(want[i].Add(30 * time.Minute)) {
			t.Fatalf("occurrence %d end = %v", i, events[i].End)
		}
	}
}

func TestCalendarRecurrenceUntil(t *testing.T) {
	now := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	start := now.AddDate(0, 0, -10)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:until",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+start.Add(time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=DAILY;UNTIL=20260212T120000Z",
		"SUMMARY:Until event",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 5, 10).Events
	if len(events) != 3 {
		t.Fatalf("expected 3 occurrences through UNTIL, got %d: %+v", len(events), events)
	}
	for i, event := range events {
		wantStart := now.AddDate(0, 0, i)
		if !event.Start.Equal(wantStart) {
			t.Fatalf("occurrence %d start = %v, want %v", i, event.Start, wantStart)
		}
	}
}

func TestCalendarRecurrenceUntilDateOnly(t *testing.T) {
	now := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	start := now.AddDate(0, 0, -10)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:until-date",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+start.Add(time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=DAILY;UNTIL=20260212",
		"SUMMARY:Until date",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 5, 10).Events
	if len(events) != 3 {
		t.Fatalf("expected 3 occurrences through date-only UNTIL, got %d: %+v", len(events), events)
	}
}

func TestCalendarRecurrenceExDate(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 2, 27, 9, 0, 0, 0, time.UTC)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:exdate",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+start.Add(time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=DAILY;COUNT=5",
		"EXDATE:20260302T090000Z",
		"SUMMARY:With exclusion",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 7, 10).Events
	want := []time.Time{
		time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC),
	}
	if len(events) != len(want) {
		t.Fatalf("expected %d occurrences after EXDATE, got %d: %+v", len(want), len(events), events)
	}
	for i := range want {
		if !events[i].Start.Equal(want[i]) {
			t.Fatalf("occurrence %d start = %v, want %v", i, events[i].Start, want[i])
		}
	}
}

func TestCalendarRecurrenceTimezoneAndDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	now := time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:tz",
		"DTSTART;TZID=America/New_York:20260306T090000",
		"DTEND;TZID=America/New_York:20260306T100000",
		"RRULE:FREQ=DAILY;COUNT=4",
		"EXDATE;TZID=America/New_York:20260308T090000",
		"SUMMARY:New York standup",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 4, 10).Events
	want := []time.Time{
		time.Date(2026, 3, 7, 9, 0, 0, 0, loc),
		time.Date(2026, 3, 9, 9, 0, 0, 0, loc),
	}
	wantOffsets := []int{-5 * 3600, -4 * 3600}
	if len(events) != len(want) {
		t.Fatalf("expected %d timezone occurrences, got %d: %+v", len(want), len(events), events)
	}
	for i := range want {
		if events[i].Start.Location().String() != "America/New_York" {
			t.Fatalf("occurrence %d location = %q", i, events[i].Start.Location())
		}
		if !events[i].Start.Equal(want[i]) {
			t.Fatalf("occurrence %d start = %v, want %v", i, events[i].Start, want[i])
		}
		if events[i].Start.Hour() != 9 {
			t.Fatalf("occurrence %d local hour = %d, want 9", i, events[i].Start.Hour())
		}
		_, offset := events[i].Start.Zone()
		if offset != wantOffsets[i] {
			t.Fatalf("occurrence %d offset = %d, want %d", i, offset, wantOffsets[i])
		}
		if !events[i].End.Equal(want[i].Add(time.Hour)) {
			t.Fatalf("occurrence %d end = %v", i, events[i].End)
		}
	}
}

func TestCalendarRecurrenceOldUnboundedEvent(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	start := time.Date(1900, 1, 1, 12, 0, 0, 0, time.UTC)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:old-unbounded",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+start.Add(time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=DAILY",
		"SUMMARY:Since 1900",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 7, 5).Events
	if len(events) != 5 {
		t.Fatalf("expected 5 bounded occurrences, got %d", len(events))
	}
	for i, event := range events {
		wantStart := now.AddDate(0, 0, i)
		if !event.Start.Equal(wantStart) {
			t.Fatalf("occurrence %d start = %v, want %v", i, event.Start, wantStart)
		}
	}
}

func TestCalendarRecurrenceMaxEvents(t *testing.T) {
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:recurring",
		"DTSTART:"+start.Format("20060102T150405Z"),
		"DTEND:"+start.Add(time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=DAILY;COUNT=10",
		"SUMMARY:Standup",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:oneoff",
		"DTSTART:20260401T090000Z",
		"DTEND:20260401T093000Z",
		"SUMMARY:Dentist",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 5, 3).Events
	if len(events) != 3 {
		t.Fatalf("expected maxEvents=3, got %d: %+v", len(events), events)
	}
	wantSummaries := []string{"Dentist", "Standup", "Standup"}
	wantStarts := []time.Time{
		time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC),
	}
	for i := range wantStarts {
		if events[i].Summary != wantSummaries[i] {
			t.Fatalf("event %d summary = %q, want %q", i, events[i].Summary, wantSummaries[i])
		}
		if !events[i].Start.Equal(wantStarts[i]) {
			t.Fatalf("event %d start = %v, want %v", i, events[i].Start, wantStarts[i])
		}
	}
}

func TestCalendarRecurrenceMonthlyAndYearly(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	monthlyStart := time.Date(2025, 12, 15, 8, 0, 0, 0, time.UTC)
	yearlyStart := time.Date(2024, 7, 4, 9, 0, 0, 0, time.UTC)
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:monthly",
		"DTSTART:"+monthlyStart.Format("20060102T150405Z"),
		"DTEND:"+monthlyStart.Add(time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=MONTHLY;BYMONTHDAY=15;COUNT=4",
		"SUMMARY:Monthly",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:yearly",
		"DTSTART:"+yearlyStart.Format("20060102T150405Z"),
		"DTEND:"+yearlyStart.Add(2*time.Hour).Format("20060102T150405Z"),
		"RRULE:FREQ=YEARLY;BYMONTH=7;BYMONTHDAY=4",
		"SUMMARY:Yearly",
		"END:VEVENT",
		"END:VCALENDAR",
	)

	events := calendarData(calendar, now, 365, 20).Events
	want := []struct {
		summary string
		start   time.Time
	}{
		{"Monthly", time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC)},
		{"Monthly", time.Date(2026, 2, 15, 8, 0, 0, 0, time.UTC)},
		{"Monthly", time.Date(2026, 3, 15, 8, 0, 0, 0, time.UTC)},
		{"Yearly", time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC)},
	}
	if len(events) != len(want) {
		t.Fatalf("expected %d monthly/yearly occurrences, got %d: %+v", len(want), len(events), events)
	}
	for i := range want {
		if events[i].Summary != want[i].summary {
			t.Fatalf("event %d summary = %q, want %q", i, events[i].Summary, want[i].summary)
		}
		if !events[i].Start.Equal(want[i].start) {
			t.Fatalf("event %d start = %v, want %v", i, events[i].Start, want[i].start)
		}
	}
}

// eventStarts lists occurrence starts of a single event built from lines.
func eventStarts(t *testing.T, now time.Time, days, maxEvents int, lines ...string) []string {
	t.Helper()
	all := append([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "BEGIN:VEVENT", "UID:test", "SUMMARY:Test"}, lines...)
	all = append(all, "END:VEVENT", "END:VCALENDAR", "")
	starts := []string{}
	for _, event := range calendarData(parseTestCalendar(t, all...), now, days, maxEvents).Events {
		starts = append(starts, event.Start.Format("01-02T15:04"))
	}
	return starts
}

func TestCalendarAllDayEventWithoutEndLastsTheWholeDay(t *testing.T) {
	calendar := parseTestCalendar(t,
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:allday",
		"DTSTART;VALUE=DATE:20261224",
		"SUMMARY:All day",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:timed",
		"DTSTART:20261224T230000Z",
		"DTEND:20261224T233000Z",
		"SUMMARY:Timed",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	)
	noon := time.Date(2026, 12, 24, 12, 0, 0, 0, time.Local)
	events := calendarData(calendar, noon, 7, 5).Events
	if len(events) != 2 || events[0].Summary != "All day" {
		t.Fatalf("all-day event is missing on its own day: %+v", events)
	}
	if !events[0].AllDay || events[1].AllDay {
		t.Fatalf("all-day flags are wrong: %+v", events)
	}
	if want := time.Date(2026, 12, 25, 0, 0, 0, 0, time.Local); !events[0].End.Equal(want) {
		t.Fatalf("all-day event ends at %s, want %s", events[0].End, want)
	}
	for _, event := range calendarData(calendar, noon.AddDate(0, 0, 2), 7, 5).Events {
		t.Fatalf("finished event is still listed: %+v", event)
	}
}

func TestCalendarSubDailyRecurrence(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{"interval", []string{"DTSTART:20261224T100000Z", "DURATION:PT10M", "RRULE:FREQ=HOURLY;INTERVAL=6"},
			[]string{"12-24T10:00", "12-24T16:00", "12-24T22:00", "12-25T04:00"}},
		{"started years ago and still running", []string{"DTSTART:20160101T003000Z", "DURATION:PT45M", "RRULE:FREQ=HOURLY"},
			[]string{"12-24T08:30", "12-24T09:30", "12-24T10:30", "12-24T11:30"}},
		{"count is used up", []string{"DTSTART:20261224T060000Z", "DURATION:PT10M", "RRULE:FREQ=HOURLY;COUNT=5"},
			[]string{"12-24T09:00", "12-24T10:00"}},
		{"filtered count", []string{"DTSTART:20261223T100000Z", "DURATION:PT10M", "RRULE:FREQ=HOURLY;BYHOUR=10,12;COUNT=3"},
			[]string{"12-24T10:00"}},
		{"until and exdate", []string{"DTSTART:20261224T100000Z", "DURATION:PT10M", "RRULE:FREQ=HOURLY;UNTIL=20261224T130000Z", "EXDATE:20261224T110000Z"},
			[]string{"12-24T10:00", "12-24T12:00", "12-24T13:00"}},
		{"minutely", []string{"DTSTART:20200101T000000Z", "DURATION:PT1M", "RRULE:FREQ=MINUTELY;INTERVAL=30"},
			[]string{"12-24T09:00", "12-24T09:30", "12-24T10:00", "12-24T10:30"}},
		{"absurd interval", []string{"DTSTART:20261224T100000Z", "DURATION:PT10M", "RRULE:FREQ=HOURLY;INTERVAL=9223372036854775"},
			[]string{"12-24T10:00"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := eventStarts(t, now, 2, 4, tt.lines...); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCalendarYearlyMonthDayWithoutMonth(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	got := eventStarts(t, now, 75, 5, "DTSTART:20261115T100000Z", "DURATION:PT1H", "RRULE:FREQ=YEARLY;BYMONTHDAY=28")
	if want := []string{"12-28T10:00", "01-28T10:00"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
