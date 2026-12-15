package widgets

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"

	"github.com/galq/blackflame/internal/config"
)

type CalendarData struct {
	Events []CalendarEvent `json:"events"`
}

type CalendarEvent struct {
	Summary  string    `json:"summary"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end,omitempty"`
	Location string    `json:"location,omitempty"`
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
	calendar, err := ics.ParseCalendar(io.LimitReader(resp.Body, 8<<20))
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
	events := make([]CalendarEvent, 0, maxEvents)
	for _, event := range calendar.Events() {
		events = append(events, calendarEventOccurrences(event, now, until, maxEvents)...)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Start.Before(events[j].Start) })
	if len(events) > maxEvents {
		events = events[:maxEvents]
	}
	return CalendarData{Events: events}
}

func calendarEventOccurrences(event *ics.VEvent, now, until time.Time, maxEvents int) []CalendarEvent {
	start, err := event.GetStartAt()
	if err != nil || start.After(until) {
		return nil
	}
	end, _ := event.GetEndAt()
	if end.IsZero() {
		end = start
	}
	summary := strings.TrimSpace(propertyValue(event.GetProperty(ics.ComponentPropertySummary)))
	if summary == "" {
		summary = "Untitled event"
	}
	location := strings.TrimSpace(propertyValue(event.GetProperty(ics.ComponentPropertyLocation)))

	rule := firstRecurrenceRule(event)
	if rule == nil {
		return singleCalendarEvent(summary, location, start, end, now)
	}
	return expandRecurringEvent(event, rule, summary, location, start, end, now, until, maxEvents)
}

func singleCalendarEvent(summary, location string, start, end, now time.Time) []CalendarEvent {
	if end.Before(now) {
		return nil
	}
	return []CalendarEvent{{
		Summary:  summary,
		Start:    start,
		End:      end,
		Location: location,
	}}
}

func firstRecurrenceRule(event *ics.VEvent) *ics.RecurrenceRule {
	rules, err := event.GetRRules()
	if err != nil || len(rules) == 0 {
		return nil
	}
	return rules[0]
}

func propertyValue(property *ics.IANAProperty) string {
	if property == nil {
		return ""
	}
	return property.Value
}
