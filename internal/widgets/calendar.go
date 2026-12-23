package widgets

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"

	"github.com/galq/blackflame/internal/config"
)

type CalendarData struct {
	Events []CalendarEvent `json:"events"`
}

type CalendarEvent struct {
	Summary string    `json:"summary"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end,omitempty"`
	// AllDay marks date-only events. Start and End are then midnight in the
	// server's timezone and only their calendar dates are meaningful.
	AllDay   bool   `json:"allDay,omitempty"`
	Location string `json:"location,omitempty"`
}

type eventTiming struct {
	start        time.Time
	duration     time.Duration
	allDay       bool
	durationDays int
}

func (t eventTiming) occurrenceEnd(candidate time.Time) time.Time {
	if !t.allDay {
		return candidate.Add(t.duration)
	}
	endDate := addDays(dateOf(candidate), t.durationDays)
	loc := candidate.Location()
	return time.Date(endDate.year, endDate.month, endDate.day,
		candidate.Hour(), candidate.Minute(), candidate.Second(), candidate.Nanosecond(), loc)
}

// occurrence builds the event starting at start. It reports false when that
// occurrence is already over.
func (t eventTiming) occurrence(summary, location string, start, now time.Time) (CalendarEvent, bool) {
	end := t.occurrenceEnd(start)
	if end.Before(now) {
		return CalendarEvent{}, false
	}
	return CalendarEvent{
		Summary:  summary,
		Start:    start,
		End:      end,
		AllDay:   t.allDay,
		Location: location,
	}, true
}

type icalDuration struct {
	duration time.Duration
	days     int
}

var icalDurationRE = regexp.MustCompile(`^([+-])?P(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$`)

func parseICalDuration(raw string) (icalDuration, bool) {
	value := strings.TrimSpace(raw)
	match := icalDurationRE.FindStringSubmatch(value)
	if match == nil {
		return icalDuration{}, false
	}
	if strings.Contains(value, "T") && match[4] == "" && match[5] == "" && match[6] == "" {
		return icalDuration{}, false
	}
	numbers := make([]int, 7)
	any := false
	for i := 2; i < len(match); i++ {
		if match[i] == "" {
			continue
		}
		n, err := strconv.Atoi(match[i])
		if err != nil {
			return icalDuration{}, false
		}
		numbers[i] = n
		any = true
	}
	if !any {
		return icalDuration{}, false
	}
	days := numbers[2]*7 + numbers[3]
	duration := time.Duration(numbers[2])*7*24*time.Hour +
		time.Duration(numbers[3])*24*time.Hour +
		time.Duration(numbers[4])*time.Hour +
		time.Duration(numbers[5])*time.Minute +
		time.Duration(numbers[6])*time.Second
	if match[1] == "-" {
		days = -days
		duration = -duration
	}
	return icalDuration{duration: duration, days: days}, true
}

func parseCalendarFeed(r io.Reader) (*ics.Calendar, error) {
	// Windows timezone identifiers (for example "Eastern Standard Time") are
	// common in feeds exported by Outlook and Microsoft 365.
	return ics.ParseCalendarWithOptions(r, ics.WithWindowsTimezoneMapping())
}

func fetchCalendar(ctx context.Context, cfg *config.CalendarWidget) (any, error) {
	client := newHTTPClient(cfg.InsecureSkipVerify)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.URL, nil)
	if err != nil {
		return nil, redactedError(err, cfg.URL)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, redactedError(err, cfg.URL)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("calendar returned %d", resp.StatusCode)
	}
	calendar, err := parseCalendarFeed(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("parse calendar: %w", err)
	}

	days := cfg.Days
	if days <= 0 {
		days = 7
	}
	maxEvents := cfg.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 5
	}
	return calendarData(calendar, time.Now(), days, maxEvents), nil
}

func calendarData(calendar *ics.Calendar, now time.Time, days, maxEvents int) CalendarData {
	if days <= 0 {
		days = 7
	}
	if maxEvents <= 0 {
		maxEvents = 5
	}
	until := now.AddDate(0, 0, days)

	type recurrenceOverride struct {
		event        *ics.VEvent
		recurrenceID time.Time
		cancelled    bool
	}
	var masters []*ics.VEvent
	masterUIDs := map[string]bool{}
	overridesByUID := map[string][]recurrenceOverride{}
	for _, event := range calendar.Events() {
		recurrenceID, hasRecurrenceID := eventRecurrenceID(event)
		if !hasRecurrenceID {
			masters = append(masters, event)
			if uid := event.Id(); uid != "" {
				masterUIDs[uid] = true
			}
			continue
		}
		uid := event.Id()
		if uid == "" {
			continue
		}
		overridesByUID[uid] = append(overridesByUID[uid], recurrenceOverride{
			event:        event,
			recurrenceID: recurrenceID,
			cancelled:    isCancelledEvent(event),
		})
	}

	events := make([]CalendarEvent, 0, maxEvents)
	for _, master := range masters {
		if isCancelledEvent(master) {
			continue
		}
		var excluded []time.Time
		if uid := master.Id(); uid != "" {
			for _, override := range overridesByUID[uid] {
				if !override.recurrenceID.IsZero() {
					excluded = append(excluded, override.recurrenceID)
				}
			}
		}
		events = append(events, calendarEventOccurrencesExcluding(master, now, until, maxEvents, excluded)...)
		if uid := master.Id(); uid != "" {
			for _, override := range overridesByUID[uid] {
				if override.cancelled {
					continue
				}
				events = append(events, calendarEventOccurrences(override.event, now, until, maxEvents)...)
			}
		}
	}
	// Feeds can include overridden instances without their master (for example
	// a server window containing only the modified occurrence). Keep those
	// standalone, but skip overrides already handled with their master.
	for _, event := range calendar.Events() {
		_, hasRecurrenceID := eventRecurrenceID(event)
		if !hasRecurrenceID || isCancelledEvent(event) {
			continue
		}
		if uid := event.Id(); uid != "" && masterUIDs[uid] {
			continue
		}
		events = append(events, calendarEventOccurrences(event, now, until, maxEvents)...)
	}

	sort.Slice(events, func(i, j int) bool { return events[i].Start.Before(events[j].Start) })
	if len(events) > maxEvents {
		events = events[:maxEvents]
	}
	return CalendarData{Events: events}
}

func calendarEventOccurrences(event *ics.VEvent, now, until time.Time, maxEvents int) []CalendarEvent {
	return calendarEventOccurrencesExcluding(event, now, until, maxEvents, nil)
}

func calendarEventOccurrencesExcluding(event *ics.VEvent, now, until time.Time, maxEvents int, excluded []time.Time) []CalendarEvent {
	timing, ok := parseEventTiming(event)
	if !ok || timing.start.After(until) {
		return nil
	}
	summary := strings.TrimSpace(propertyValue(event.GetProperty(ics.ComponentPropertySummary)))
	if summary == "" {
		summary = "Untitled event"
	}
	location := strings.TrimSpace(propertyValue(event.GetProperty(ics.ComponentPropertyLocation)))
	exdates, _ := event.GetExDates()
	if len(excluded) > 0 {
		exdates = append(append([]time.Time(nil), exdates...), excluded...)
	}
	rdates, _ := event.GetRDates()

	rule := firstRecurrenceRule(event)
	if rule == nil {
		if len(rdates) == 0 {
			return singleCalendarEvent(summary, location, timing, now)
		}
		starts := make([]time.Time, 0, 1+len(rdates))
		starts = append(starts, timing.start)
		for _, rdate := range rdates {
			if timing.allDay {
				d := dateOf(rdate)
				rdate = time.Date(d.year, d.month, d.day,
					timing.start.Hour(), timing.start.Minute(), timing.start.Second(), timing.start.Nanosecond(), timing.start.Location())
			}
			starts = append(starts, rdate)
		}
		return fixedCalendarEvents(summary, location, starts, timing, exdates, now, until, maxEvents)
	}
	return expandRecurringEvent(event, rule, summary, location, timing, exdates, rdates, now, until, maxEvents)
}

func fixedCalendarEvents(summary, location string, starts []time.Time, timing eventTiming, exdates []time.Time, now, until time.Time, maxEvents int) []CalendarEvent {
	sort.Slice(starts, func(i, j int) bool { return starts[i].Before(starts[j]) })
	results := make([]CalendarEvent, 0, maxEvents)
	for _, candidate := range starts {
		if candidate.After(until) {
			continue
		}
		if isExcludedDate(candidate, exdates) || containsTime(results, candidate) {
			continue
		}
		occurrence, ok := timing.occurrence(summary, location, candidate, now)
		if !ok {
			continue
		}
		results = append(results, occurrence)
		if len(results) >= maxEvents {
			break
		}
	}
	return results
}

func containsTime(events []CalendarEvent, candidate time.Time) bool {
	for _, event := range events {
		if event.Start.Equal(candidate) {
			return true
		}
	}
	return false
}

func parseEventTiming(event *ics.VEvent) (eventTiming, bool) {
	start, err := event.GetStartAt()
	if err != nil || start.IsZero() {
		return eventTiming{}, false
	}
	allDay := isDateOnlyProperty(event.GetProperty(ics.ComponentPropertyDtStart))
	end, endErr := event.GetEndAt()
	var duration icalDuration
	var hasDuration bool
	if prop := event.GetProperty(ics.ComponentPropertyDuration); prop != nil {
		duration, hasDuration = parseICalDuration(prop.Value)
	}
	if endErr != nil || end.IsZero() {
		if hasDuration {
			if allDay && duration.days > 0 {
				endDate := addDays(dateOf(start), duration.days)
				end = time.Date(endDate.year, endDate.month, endDate.day,
					start.Hour(), start.Minute(), start.Second(), start.Nanosecond(), start.Location())
			} else {
				end = start.Add(duration.duration)
			}
		} else {
			end = start
		}
	}
	if end.Before(start) {
		end = start
	}
	timing := eventTiming{
		start:    start,
		duration: end.Sub(start),
		allDay:   allDay,
	}
	if allDay {
		timing.durationDays = int(civilDayNumber(dateOf(end)) - civilDayNumber(dateOf(start)))
		if timing.durationDays <= 0 {
			timing.durationDays = 1
		}
	}
	return timing, true
}

func singleCalendarEvent(summary, location string, timing eventTiming, now time.Time) []CalendarEvent {
	occurrence, ok := timing.occurrence(summary, location, timing.start, now)
	if !ok {
		return nil
	}
	return []CalendarEvent{occurrence}
}

func firstRecurrenceRule(event *ics.VEvent) *ics.RecurrenceRule {
	rules, err := event.GetRRules()
	if err != nil || len(rules) == 0 {
		return nil
	}
	return rules[0]
}

func eventRecurrenceID(event *ics.VEvent) (time.Time, bool) {
	if event.GetProperty(ics.ComponentPropertyRecurrenceId) == nil {
		return time.Time{}, false
	}
	id, err := event.GetRecurrenceID()
	if err != nil {
		return time.Time{}, true
	}
	return id, true
}

func isCancelledEvent(event *ics.VEvent) bool {
	status := event.GetProperty(ics.ComponentPropertyStatus)
	if status == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(status.Value), string(ics.ObjectStatusCancelled))
}

func propertyValue(property *ics.IANAProperty) string {
	if property == nil {
		return ""
	}
	return property.Value
}
