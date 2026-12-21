package widgets

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func loadFixtureEvents(t *testing.T, name string, now time.Time, days, maxEvents int) []CalendarEvent {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	calendar, err := parseCalendarFeed(file)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return calendarData(calendar, now, days, maxEvents).Events
}

func TestCalendarGoogleCalendarFeed(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	events := loadFixtureEvents(t, "google_calendar.ics", now, 8, 20)
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		start    time.Time
		summary  string
		location string
	}{
		{time.Date(2026, 11, 16, 9, 30, 0, 0, loc), "Daily sync with a deliberately long summary that is folded across two lines", "Room 1"},
		{time.Date(2026, 11, 18, 9, 30, 0, 0, loc), "Daily sync with a deliberately long summary that is folded across two lines", "Room 1"},
		{time.Date(2026, 11, 23, 10, 30, 0, 0, loc), "Daily sync (moved)", "Room 2"},
	}
	if len(events) != len(want) {
		t.Fatalf("expected %d Google Calendar events, got %d: %+v", len(want), len(events), events)
	}
	for i, expected := range want {
		if !events[i].Start.Equal(expected.start) {
			t.Errorf("event %d start = %v, want %v", i, events[i].Start, expected.start)
		}
		if events[i].Summary != expected.summary {
			t.Errorf("event %d summary = %q, want %q", i, events[i].Summary, expected.summary)
		}
		if events[i].Location != expected.location {
			t.Errorf("event %d location = %q, want %q", i, events[i].Location, expected.location)
		}
		if !events[i].End.Equal(expected.start.Add(30 * time.Minute)) {
			t.Errorf("event %d end = %v", i, events[i].End)
		}
	}
}

func TestCalendarOutlookFeed(t *testing.T) {
	now := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	events := loadFixtureEvents(t, "outlook.ics", now, 30, 20)
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Time{
		time.Date(2026, 11, 2, 14, 0, 0, 0, loc),
		time.Date(2026, 11, 16, 14, 0, 0, 0, loc),
		time.Date(2026, 11, 23, 14, 0, 0, 0, loc),
		time.Date(2026, 11, 30, 14, 0, 0, 0, loc),
	}
	if len(events) != len(want) {
		t.Fatalf("expected %d Outlook events, got %d: %+v", len(want), len(events), events)
	}
	for i, expected := range want {
		if !events[i].Start.Equal(expected) {
			t.Errorf("event %d start = %v, want %v", i, events[i].Start, expected)
		}
		if !events[i].End.Equal(expected.Add(45 * time.Minute)) {
			t.Errorf("event %d end = %v, want %v", i, events[i].End, expected.Add(45*time.Minute))
		}
		if events[i].Summary != "Weekly review" {
			t.Errorf("event %d summary = %q", i, events[i].Summary)
		}
	}
}

func TestCalendarAppleFeed(t *testing.T) {
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	events := loadFixtureEvents(t, "apple.ics", now, 92, 20)
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		start   time.Time
		summary string
	}{
		{time.Date(2026, 10, 6, 18, 30, 0, 0, loc), "Bin collection"},
		{time.Date(2026, 10, 30, 16, 0, 0, 0, loc), "Month-end report"},
		{time.Date(2026, 11, 3, 18, 30, 0, 0, loc), "Bin collection"},
		{time.Date(2026, 11, 12, 12, 0, 0, 0, loc), "Ad-hoc lunch"},
		{time.Date(2026, 11, 19, 12, 0, 0, 0, loc), "Ad-hoc lunch"},
		{time.Date(2026, 11, 26, 12, 0, 0, 0, loc), "Ad-hoc lunch"},
		{time.Date(2026, 11, 30, 16, 0, 0, 0, loc), "Month-end report"},
		{time.Date(2026, 12, 1, 18, 30, 0, 0, loc), "Bin collection"},
		{time.Date(2026, 12, 31, 16, 0, 0, 0, loc), "Month-end report"},
	}
	if len(events) != len(want) {
		t.Fatalf("expected %d Apple Calendar events, got %d: %+v", len(want), len(events), events)
	}
	for i, expected := range want {
		if !events[i].Start.Equal(expected.start) {
			t.Errorf("event %d start = %v, want %v", i, events[i].Start, expected.start)
		}
		if events[i].Summary != expected.summary {
			t.Errorf("event %d summary = %q, want %q", i, events[i].Summary, expected.summary)
		}
	}
}
