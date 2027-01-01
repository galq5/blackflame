package widgets

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galq/blackflame/internal/config"
)

func TestPiHoleV5(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/stats/summary" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/admin/api.php" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"dns_queries_today":100,"ads_blocked_today":20,"ads_percentage_today":20,"domains_being_blocked":1000,"status":"enabled"}`)
	}))
	defer server.Close()

	data, err := fetchPiHole(context.Background(), &config.PiHoleWidget{
		URL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	pi := data.(PiHoleData)
	if pi.Queries != 100 || pi.Blocked != 20 || pi.PercentBlocked != 20 || pi.DomainsBlocked != 1000 {
		t.Fatalf("unexpected Pi-hole data: %+v", pi)
	}
}

const testPiHoleSecret = "test-pihole-secret"

type fakePiHole struct {
	mu            sync.Mutex
	secret        string
	sessions      map[string]bool
	nextSID       int
	logins        int
	logouts       int
	v5Requests    int
	maxActive     int
	summaryStatus int
	summaryCancel context.CancelFunc
}

func newFakePiHole(secret string) *fakePiHole {
	return &fakePiHole{secret: secret, sessions: map[string]bool{}}
}

func (f *fakePiHole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/auth":
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if body.Password != f.secret {
			f.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if len(f.sessions) >= 16 {
			f.mu.Unlock()
			http.Error(w, "API seats exceeded", http.StatusTooManyRequests)
			return
		}
		f.nextSID++
		sid := fmt.Sprintf("sid-%d", f.nextSID)
		f.sessions[sid] = true
		f.logins++
		if active := len(f.sessions); active > f.maxActive {
			f.maxActive = active
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"session":{"sid":%q}}`, sid)
	case r.Method == http.MethodDelete && r.URL.Path == "/api/auth":
		sid := r.Header.Get("X-FTL-SID")
		f.mu.Lock()
		defer f.mu.Unlock()
		if sid == "" || !f.sessions[sid] {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		delete(f.sessions, sid)
		f.logouts++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/api/stats/summary":
		sid := r.Header.Get("X-FTL-SID")
		f.mu.Lock()
		valid := sid != "" && f.sessions[sid]
		status := f.summaryStatus
		if status == 0 {
			status = http.StatusOK
		}
		cancel := f.summaryCancel
		f.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if !valid {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_, _ = io.WriteString(w, `{"queries":{"total":250,"blocked":50,"percent_blocked":20},"gravity":{"domains_being_blocked":5000},"status":"enabled"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/admin/api.php":
		if f.secret != "" && r.URL.Query().Get("auth") != f.secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.v5Requests++
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"dns_queries_today":100,"ads_blocked_today":20,"ads_percentage_today":20,"domains_being_blocked":1000,"status":"enabled"}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakePiHole) snapshot() (active, logins, logouts, v5Requests, maxActive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions), f.logins, f.logouts, f.v5Requests, f.maxActive
}

func TestPiHoleV6ReleasesSessions(t *testing.T) {
	t.Setenv("BLACKFLAME_TEST_PIHOLE_SECRET", testPiHoleSecret)
	fake := newFakePiHole(testPiHoleSecret)
	server := httptest.NewServer(fake)
	defer server.Close()

	cfg := &config.PiHoleWidget{
		URL:    server.URL,
		Secret: config.SecretRef{Env: "BLACKFLAME_TEST_PIHOLE_SECRET"},
	}
	for i := 0; i < 20; i++ {
		data, err := fetchPiHole(context.Background(), cfg)
		if err != nil {
			t.Fatalf("refresh %d failed: %v", i, err)
		}
		pi := data.(PiHoleData)
		if pi.Queries != 250 || pi.Blocked != 50 || pi.PercentBlocked != 20 || pi.DomainsBlocked != 5000 || pi.Status != "enabled" {
			t.Fatalf("refresh %d: unexpected Pi-hole data: %+v", i, pi)
		}
	}

	active, logins, logouts, v5Requests, maxActive := fake.snapshot()
	if active != 0 {
		t.Fatalf("Pi-hole sessions leaked: %d active", active)
	}
	if logins != 20 || logouts != 20 {
		t.Fatalf("expected all sessions logged out, got logins=%d logouts=%d", logins, logouts)
	}
	if maxActive > 1 {
		t.Fatalf("expected at most one active session, got %d", maxActive)
	}
	if v5Requests != 0 {
		t.Fatalf("unexpected v5 fallback requests: %d", v5Requests)
	}
}

func TestPiHoleV6NeverSendsPasswordInURL(t *testing.T) {
	tests := []struct {
		name          string
		password      string
		summaryStatus int
		wantError     string
		wantLogins    int
	}{
		{"summary error", testPiHoleSecret, http.StatusInternalServerError, "returned 500", 1},
		{"wrong password", "wrong-password", http.StatusOK, "v6 login returned 401", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BLACKFLAME_TEST_PIHOLE_SECRET", tt.password)
			fake := newFakePiHole(testPiHoleSecret)
			fake.summaryStatus = tt.summaryStatus
			var leaked atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.String(), tt.password) {
					leaked.Store(true)
				}
				fake.ServeHTTP(w, r)
			}))
			defer server.Close()

			_, err := fetchPiHole(context.Background(), &config.PiHoleWidget{
				URL:    server.URL,
				Secret: config.SecretRef{Env: "BLACKFLAME_TEST_PIHOLE_SECRET"},
			})
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error %v does not explain the v6 failure %q", err, tt.wantError)
			}
			if leaked.Load() {
				t.Fatal("v6 password was sent in a URL")
			}
			active, logins, logouts, v5Requests, _ := fake.snapshot()
			if active != 0 || logins != tt.wantLogins || logouts != tt.wantLogins || v5Requests != 0 {
				t.Fatalf("active=%d logins=%d logouts=%d v5Requests=%d", active, logins, logouts, v5Requests)
			}
		})
	}
}

func TestPiHoleTruncatedLoginDoesNotSendPasswordInURL(t *testing.T) {
	t.Setenv("BLACKFLAME_TEST_PIHOLE_SECRET", testPiHoleSecret)
	var leaked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), testPiHoleSecret) {
			leaked.Store(true)
		}
		if r.URL.Path != "/api/auth" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"session":{"sid":`)
	}))
	defer server.Close()
	if _, err := fetchPiHole(context.Background(), &config.PiHoleWidget{
		URL:    server.URL,
		Secret: config.SecretRef{Env: "BLACKFLAME_TEST_PIHOLE_SECRET"},
	}); err == nil {
		t.Fatal("expected a truncated login to fail")
	}
	if leaked.Load() {
		t.Fatal("password was sent in a URL after a truncated login response")
	}
}

func TestPiHoleV5WithToken(t *testing.T) {
	t.Setenv("BLACKFLAME_TEST_PIHOLE_SECRET", testPiHoleSecret)
	// A v5 web server answers unknown paths with a 404 page or, depending on
	// the host name, with a redirect to its HTML admin page.
	for _, redirect := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/admin/":
				_, _ = io.WriteString(w, "<!doctype html><title>Pi-hole</title>")
			case r.URL.Path == "/admin/api.php" && r.URL.Query().Get("auth") == testPiHoleSecret:
				_, _ = io.WriteString(w, `{"dns_queries_today":100,"status":"enabled"}`)
			case redirect:
				http.Redirect(w, r, "/admin/", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
		}))
		data, err := fetchPiHole(context.Background(), &config.PiHoleWidget{
			URL:    server.URL,
			Secret: config.SecretRef{Env: "BLACKFLAME_TEST_PIHOLE_SECRET"},
		})
		server.Close()
		if err != nil {
			t.Fatalf("redirect=%v: %v", redirect, err)
		}
		if pi := data.(PiHoleData); pi.Queries != 100 || pi.Status != "enabled" {
			t.Fatalf("redirect=%v: unexpected data %+v", redirect, pi)
		}
	}
}

func TestPiHoleV6LogsOutWhenRefreshContextCanceled(t *testing.T) {
	t.Setenv("BLACKFLAME_TEST_PIHOLE_SECRET", testPiHoleSecret)
	fake := newFakePiHole(testPiHoleSecret)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.summaryCancel = cancel
	server := httptest.NewServer(fake)
	defer server.Close()

	if _, err := fetchPiHole(ctx, &config.PiHoleWidget{
		URL:    server.URL,
		Secret: config.SecretRef{Env: "BLACKFLAME_TEST_PIHOLE_SECRET"},
	}); err == nil {
		t.Fatal("expected fetch to fail with canceled context")
	}

	active, logins, logouts, _, _ := fake.snapshot()
	if active != 0 || logins != 1 || logouts != 1 {
		t.Fatalf("session leaked after canceled refresh: active=%d logins=%d logouts=%d", active, logins, logouts)
	}
}

func TestPrometheusAndCache(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"status":"success","data":{"result":[{"metric":{},"value":[123,"42.5"]}]}}`)
	}))
	defer server.Close()

	cfg := config.Widgets{Prometheus: &config.PrometheusWidget{
		WidgetBase: config.WidgetBase{Enabled: true, RefreshSeconds: 60},
		URL:        server.URL,
		Queries:    []config.PrometheusQuery{{Label: "Test", Query: "up"}},
	}}
	manager := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	first := manager.Cards(context.Background(), cfg, false)
	if len(first) != 1 || first[0].Error != "" {
		t.Fatalf("unexpected card: %+v", first)
	}
	data := first[0].Data.(PrometheusData)
	if len(data.Queries) != 1 || data.Queries[0].Value != 42.5 {
		t.Fatalf("unexpected Prometheus data: %+v", data)
	}
	_ = manager.Cards(context.Background(), cfg, false)
	if requests.Load() != 1 {
		t.Fatalf("expected one cached request, got %d", requests.Load())
	}
	public := *cfg.Prometheus
	public.Public = true
	public.Queries = []config.PrometheusQuery{{Label: "Public", Query: "up"}}
	cards := manager.Cards(context.Background(), config.Widgets{Prometheus: &public}, true)
	if len(cards) != 1 || cards[0].Error != "" {
		t.Fatalf("unexpected public cards: %+v", cards)
	}
	if queries := cards[0].Data.(PrometheusData).Queries; len(queries) != 1 || queries[0].Label != "Public" {
		t.Fatalf("public widget reused private data: %+v", queries)
	}
	if requests.Load() != 2 {
		t.Fatalf("expected a fresh request for changed widget settings, got %d", requests.Load())
	}
}

func TestCardsKeepOrderWhenFirstWidgetIsSlow(t *testing.T) {
	othersServed := make(chan struct{})
	var pending atomic.Int32
	pending.Store(2)
	served := func() {
		if pending.Add(-1) == 0 {
			close(othersServed)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/stats/summary":
			// Finish last, well after the widgets listed behind this one.
			select {
			case <-othersServed:
				time.Sleep(50 * time.Millisecond)
			case <-time.After(5 * time.Second):
			}
			_, _ = io.WriteString(w, `{"queries":{"total":1}}`)
		case "/api/v1/query":
			_, _ = io.WriteString(w, `{"status":"success","data":{"result":[]}}`)
			served()
		case "/feed.ics":
			_, _ = io.WriteString(w, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n")
			served()
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	enabled := config.WidgetBase{Enabled: true}
	cfg := config.Widgets{
		PiHole: &config.PiHoleWidget{WidgetBase: enabled, URL: server.URL},
		Prometheus: &config.PrometheusWidget{
			WidgetBase: enabled,
			URL:        server.URL,
			Queries:    []config.PrometheusQuery{{Label: "Up", Query: "up"}},
		},
		Calendar: &config.CalendarWidget{WidgetBase: enabled, URL: server.URL + "/feed.ics", Days: 7, MaxEvents: 5},
	}
	manager := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	// The first round fetches, the later ones are served from the cache.
	for round := range 20 {
		var got []string
		for _, card := range manager.Cards(context.Background(), cfg, false) {
			if card.Error != "" {
				t.Fatalf("round %d: %s failed: %s", round, card.Type, card.Error)
			}
			got = append(got, card.Type)
		}
		if order := strings.Join(got, ","); order != "pihole,prometheus,calendar" {
			t.Fatalf("round %d: unexpected card order %s", round, order)
		}
	}
}

func TestCalendar(t *testing.T) {
	start := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	ics := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:test",
		"DTSTAMP:" + start.Format("20060102T150405Z"),
		"DTSTART:" + start.Format("20060102T150405Z"),
		"DTEND:" + start.Add(time.Hour).Format("20060102T150405Z"),
		"SUMMARY:Test event",
		"LOCATION:Home",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, ics)
	}))
	defer server.Close()

	data, err := fetchCalendar(context.Background(), &config.CalendarWidget{
		URL:       server.URL,
		Days:      7,
		MaxEvents: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	calendar := data.(CalendarData)
	if len(calendar.Events) != 1 || calendar.Events[0].Summary != "Test event" || calendar.Events[0].Location != "Home" {
		t.Fatalf("unexpected calendar data: %+v", calendar)
	}
}

func TestWidgetValidation(t *testing.T) {
	cfg := config.Default()
	cfg.Widgets.Prometheus = &config.PrometheusWidget{
		WidgetBase: config.WidgetBase{Enabled: true},
		URL:        "not-a-url",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid Prometheus widget to fail validation")
	}
	cfg.Widgets.Prometheus = nil
	cfg.Widgets.Calendar = &config.CalendarWidget{
		WidgetBase: config.WidgetBase{Enabled: true},
		URL:        "https://example.com/calendar.ics",
		Days:       0,
		MaxEvents:  0,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid calendar widget to fail validation")
	}
}

func TestRedactURLHidesSecrets(t *testing.T) {
	redacted := redactURL("http://pihole.local/admin/api.php?summaryRaw=&auth=supersecret")
	if strings.Contains(redacted, "supersecret") {
		t.Fatalf("secret leaked into error URL: %s", redacted)
	}
	if !strings.Contains(redacted, "auth=REDACTED") {
		t.Fatalf("expected the auth parameter to be masked: %s", redacted)
	}
	unchanged := redactURL("http://prometheus.local/api/v1/query?query=up")
	if unchanged != "http://prometheus.local/api/v1/query?query=up" {
		t.Fatalf("non-sensitive URL was rewritten: %s", unchanged)
	}
}

func TestTransportErrorRedactsSecrets(t *testing.T) {
	client := newHTTPClient(false)
	client.Timeout = 100 * time.Millisecond
	var target any
	secretURL := "http://127.0.0.1:1/admin/api.php?auth=supersecret&summaryRaw="
	err := getJSON(context.Background(), client, secretURL, nil, &target)
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("transport error leaked a query secret: %v", err)
	}
	if !strings.Contains(err.Error(), "auth=REDACTED") {
		t.Fatalf("expected redacted URL in error: %v", err)
	}
}
