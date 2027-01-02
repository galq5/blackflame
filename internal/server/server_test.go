package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galq/blackflame/internal/auth"
	"github.com/galq/blackflame/internal/config"
	"github.com/galq/blackflame/internal/discovery"
	"github.com/galq/blackflame/internal/events"
	"github.com/galq/blackflame/internal/icons"
	"github.com/galq/blackflame/internal/metrics"
	"github.com/galq/blackflame/internal/runtime"
	"github.com/galq/blackflame/internal/status"
	"github.com/galq/blackflame/internal/store"
	"github.com/galq/blackflame/internal/version"
	"github.com/galq/blackflame/internal/weather"
)

func testApp(t *testing.T) (*App, func()) {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDefaults(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfgStore, err := store.NewSQLiteStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	authManager, err := auth.New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := events.NewHub()
	registry := metrics.New()
	app := &App{
		Mode:    config.ModeUI,
		Store:   cfgStore,
		DB:      db,
		Runtime: runtime.NewSQLite(db),
		Auth:    authManager,
		Icons:   icons.New(db, "http://127.0.0.1:1", logger),
		Events:  hub,
		Metrics: registry,
		Logger:  logger,
		Version: version.Get(),
		Started: time.Now(),
	}
	app.Status = status.New(db, hub, logger, registry, func() *config.Config {
		return app.Config(context.Background())
	})
	app.Discovery = discovery.New(nil, logger, registry, func() *config.Config {
		return app.Config(context.Background())
	}, nil)
	app.Weather = weather.New()
	return app, func() {
		cfgStore.Close()
		db.Close()
	}
}

func TestHealthAndBasePath(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "/blackflame", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	response, err := http.Get(ts.URL + "/blackflame/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("health returned %d", response.StatusCode)
	}
	response2, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer response2.Body.Close()
	if response2.StatusCode != http.StatusOK {
		t.Fatalf("health endpoint outside base path should remain available, got %d", response2.StatusCode)
	}

	responseVersion, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	defer responseVersion.Body.Close()
	if responseVersion.StatusCode != http.StatusNotFound {
		t.Fatalf("expected API outside base path to be rejected, got %d", responseVersion.StatusCode)
	}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response3, err := client.Get(ts.URL + "/blackflame")
	if err != nil {
		t.Fatal(err)
	}
	defer response3.Body.Close()
	if response3.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("expected redirect, got %d", response3.StatusCode)
	}
}

func TestSetupPrivateContentAndCSRF(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	bootstrap, err := client.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	var anonymous bootstrapResponse
	if err := json.NewDecoder(bootstrap.Body).Decode(&anonymous); err != nil {
		t.Fatal(err)
	}
	bootstrap.Body.Close()
	if !anonymous.SetupRequired || anonymous.Authenticated {
		t.Fatalf("unexpected anonymous auth state: %+v", anonymous)
	}

	setupBody := bytes.NewBufferString(`{"password":"testpass123"}`)
	setup, err := client.Post(ts.URL+"/api/v1/auth/setup", "application/json", setupBody)
	if err != nil {
		t.Fatal(err)
	}
	var setupResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(setup.Body).Decode(&setupResponse); err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()
	if setupResponse.CSRF == "" {
		t.Fatal("missing CSRF token")
	}

	payload := map[string]any{
		"boardId": 1, "sectionId": 1, "kind": "app", "name": "Private App",
		"url": "https://private.example.com", "public": false, "checkEnabled": true,
	}
	body, _ := json.Marshal(payload)
	request, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/items", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected CSRF rejection, got %d", response.StatusCode)
	}

	request, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/items", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-CSRF-Token", setupResponse.CSRF)
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create item returned %d", response.StatusCode)
	}

	anonymousResponse, err := http.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	anonymousBody, _ := io.ReadAll(anonymousResponse.Body)
	anonymousResponse.Body.Close()
	if strings.Contains(string(anonymousBody), "Private App") {
		t.Fatal("private item leaked to anonymous bootstrap")
	}

	authenticated, err := client.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	authenticatedBody, _ := io.ReadAll(authenticated.Body)
	authenticated.Body.Close()
	if !strings.Contains(string(authenticatedBody), "Private App") {
		t.Fatal("authenticated bootstrap is missing private item")
	}

	logout, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/logout", nil)
	logoutResponse, err := client.Do(logout)
	if err != nil {
		t.Fatal(err)
	}
	logoutResponse.Body.Close()
	if logoutResponse.StatusCode != http.StatusForbidden {
		t.Fatalf("expected CSRF rejection on logout, got %d", logoutResponse.StatusCode)
	}
	logout, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/logout", nil)
	logout.Header.Set("X-CSRF-Token", setupResponse.CSRF)
	logoutResponse, err = client.Do(logout)
	if err != nil {
		t.Fatal(err)
	}
	logoutResponse.Body.Close()
	if logoutResponse.StatusCode != http.StatusNoContent {
		t.Fatalf("logout returned %d", logoutResponse.StatusCode)
	}
}

func TestGitOpsModeIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "blackflame.yaml")
	yaml := `version: 1
boards:
  - slug: home
    name: Home
    sections:
      - name: Apps
        items:
          - kind: app
            name: Public App
            url: https://public.example.com
          - kind: app
            name: Secret App
            url: https://secret.example.com
            public: false
`
	if err := os.WriteFile(configPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgStore, err := config.NewYAMLStore(context.Background(), configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cfgStore.Close()
	db, err := store.OpenSQLite(filepath.Join(dir, "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	authManager, err := auth.New(context.Background(), db, "gitpass123")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := events.NewHub()
	registry := metrics.New()
	app := &App{
		Mode:    config.ModeGitOps,
		Store:   cfgStore,
		DB:      db,
		Runtime: runtime.NewSQLite(db),
		Auth:    authManager,
		Icons:   icons.New(db, "http://127.0.0.1:1", logger),
		Events:  hub,
		Metrics: registry,
		Logger:  logger,
		Version: version.Get(),
		Started: time.Now(),
	}
	app.Status = status.New(db, hub, logger, registry, func() *config.Config { return app.Config(context.Background()) })
	app.Discovery = discovery.New(nil, logger, registry, func() *config.Config { return app.Config(context.Background()) }, nil)
	app.Weather = weather.New()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	anonymous, err := http.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(anonymous.Body)
	anonymous.Body.Close()
	if strings.Contains(string(body), "Secret App") {
		t.Fatal("private item leaked in GitOps public bootstrap")
	}
	if !strings.Contains(string(body), `"readOnly":true`) {
		t.Fatal("GitOps bootstrap is not marked read-only")
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	login, err := client.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewBufferString(`{"password":"gitpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var loginResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(login.Body).Decode(&loginResponse); err != nil {
		t.Fatal(err)
	}
	login.Body.Close()

	request, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/items", bytes.NewBufferString(`{}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-CSRF-Token", loginResponse.CSRF)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("expected read-only conflict, got %d", response.StatusCode)
	}
}

func TestLayoutSettingsPersist(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	setup, err := client.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var setupResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(setup.Body).Decode(&setupResponse); err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()

	body := bytes.NewBufferString(`{"layout":{"showHero":true,"showSearch":false,"showClock":true,"showWeather":false}}`)
	request, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/settings", body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-CSRF-Token", setupResponse.CSRF)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("layout update returned %d", response.StatusCode)
	}

	bootstrap, err := client.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	var boot bootstrapResponse
	if err := json.NewDecoder(bootstrap.Body).Decode(&boot); err != nil {
		t.Fatal(err)
	}
	bootstrap.Body.Close()
	layout := boot.Config.Layout
	if !layout.ShowHero || layout.ShowSearch || !layout.ShowClock || layout.ShowWeather {
		t.Fatalf("unexpected layout: %+v", layout)
	}
}

func TestInvalidSettingsDoNotMutateSnapshot(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	setup, err := client.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var setupResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(setup.Body).Decode(&setupResponse); err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()

	before, err := client.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	var beforeResponse bootstrapResponse
	if err := json.NewDecoder(before.Body).Decode(&beforeResponse); err != nil {
		t.Fatal(err)
	}
	before.Body.Close()

	body := bytes.NewBufferString(`{
		"theme": {"preset": "nord"},
		"search": {"providers": [{"name": "Bad", "prefix": "/bad", "url": "https://example.com/no-placeholder"}]}
	}`)
	request, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/settings", body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-CSRF-Token", setupResponse.CSRF)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected invalid settings to be rejected, got %d", response.StatusCode)
	}

	after, err := client.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	var afterResponse bootstrapResponse
	if err := json.NewDecoder(after.Body).Decode(&afterResponse); err != nil {
		t.Fatal(err)
	}
	after.Body.Close()
	if afterResponse.Config.Theme.Preset != beforeResponse.Config.Theme.Preset {
		t.Fatalf("failed settings update mutated theme: %q -> %q", beforeResponse.Config.Theme.Preset, afterResponse.Config.Theme.Preset)
	}
	if len(afterResponse.Config.Search.Providers) != len(beforeResponse.Config.Search.Providers) {
		t.Fatal("failed settings update mutated search providers")
	}
}

func TestWidgetsEndpointWithNoIntegrations(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	response, err := http.Get(ts.URL + "/api/v1/widgets")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("widgets endpoint returned %d", response.StatusCode)
	}
	body, _ := io.ReadAll(response.Body)
	if !strings.Contains(string(body), `"widgets":[]`) {
		t.Fatalf("expected empty widgets, got %s", body)
	}
}

func TestCustomCSSIsEmptyButValid(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	response, err := http.Get(ts.URL + "/custom.css")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("custom.css returned %d", response.StatusCode)
	}
	if contentType := response.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/css") {
		t.Fatalf("unexpected content type %q", contentType)
	}
}

func TestLiveStatusAndMetricsRespectVisibilityChanges(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	board := app.Store.Snapshot().Config.Boards[0]
	item := store.ItemInput{
		BoardID: board.ID, SectionID: board.Sections[0].ID, Kind: "app",
		Name: "Service", URL: target.URL, Public: true, CheckEnabled: true,
	}
	id, err := store.CreateItem(ctx, app.DB, item)
	if err != nil {
		t.Fatal(err)
	}
	publicID, err := store.CreateItem(ctx, app.DB, item)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	privateKey := (config.Item{ID: id}).Key(board.Slug)
	publicKey := (config.Item{ID: publicID}).Key(board.Slug)
	decorated := app.Config(ctx).Boards[0].Sections[0].Items[0].StatusKey
	raw := app.Store.Snapshot().Config.Boards[0].Sections[0].Items[0].StatusKey
	if decorated != privateKey || raw != "" {
		t.Fatalf("expected a decorated copy and an unchanged snapshot, got %q and %q", decorated, raw)
	}

	updates, unsubscribe := app.Events.Subscribe()
	defer unsubscribe()
	statusCtx, stopStatus := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.Status.Start(statusCtx)
	}()
	defer func() {
		stopStatus()
		<-done
	}()
	for range 2 {
		select {
		case <-updates:
		case <-ctx.Done():
			t.Fatal("status checks did not complete")
		}
	}

	handler := New(app, "127.0.0.1:0", "", time.Second).Handler()
	ts := httptest.NewServer(handler)
	defer ts.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	initial, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(initial, privateKey) {
		t.Fatalf("initial events omitted the visible item: %q %v", initial, err)
	}
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	item.Public = false
	if err := store.UpdateItem(ctx, app.DB, id, item); err != nil {
		t.Fatal(err)
	}
	if err := app.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	app.Events.Publish("status", status.Result{Key: privateKey, Up: true})
	app.Events.Publish("status", status.Result{Key: publicKey, Up: true})
	event, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(event, `"key":"`+publicKey+`"`) {
		t.Fatalf("expected only the still-public item in the stream: %q %v", event, err)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || strings.Contains(body, privateKey+`"`) || !strings.Contains(body, publicKey+`"`) {
		t.Fatalf("metrics did not respect item visibility: %d\n%s", recorder.Code, body)
	}
}

func TestHandleStoreErrorMapping(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	srv := &Server{app: app, logger: app.Logger}

	recorder := httptest.NewRecorder()
	srv.handleStoreError(recorder, store.ErrNotFound)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for ErrNotFound, got %d", recorder.Code)
	}

	// A duplicate board slug is a driver unique violation.
	_, err := store.CreateBoard(context.Background(), app.DB, "home", "Duplicate", true)
	if err == nil {
		t.Fatal("expected duplicate slug insert to fail")
	}
	recorder = httptest.NewRecorder()
	srv.handleStoreError(recorder, err)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("expected 409 for unique violation, got %d", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "UNIQUE constraint failed") {
		t.Fatalf("driver error text leaked to the client: %s", recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	srv.handleStoreError(recorder, errors.New("database is locked: /data/blackflame.db"))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for unknown store errors, got %d", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "database is locked") {
		t.Fatalf("internal error text leaked to the client: %s", recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	srv.handleStoreError(recorder, fmt.Errorf("%w: bad reference", store.ErrInvalidInput))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid input, got %d", recorder.Code)
	}
}

func setupAdminClient(t *testing.T, ts *httptest.Server) (*http.Client, string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	response, err := client.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("setup returned %d", response.StatusCode)
	}
	var payload struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	return client, payload.CSRF
}

func TestSetupRejectsCrossSiteAndNonJSON(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	body := `{"password":"attackerpass","pad":"="}`
	request, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/setup", strings.NewReader(body))
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set("Origin", "https://evil.example")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site setup should be forbidden, got %d", response.StatusCode)
	}

	request, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/setup", strings.NewReader(body))
	request.Header.Set("Content-Type", "text/plain")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain setup should be rejected, got %d", response.StatusCode)
	}

	response, err = http.Post(ts.URL+"/api/v1/auth/setup", "application/json", strings.NewReader(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("valid setup returned %d", response.StatusCode)
	}
}

func TestPatchPreservesVisibility(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	client, csrf := setupAdminClient(t, ts)

	do := func(method, path, body string) (int, []byte) {
		request, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			request.Header.Set("X-CSRF-Token", csrf)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return response.StatusCode, data
	}

	status, body := do(http.MethodPost, "/api/v1/boards", `{"slug":"private-board","name":"Private Board","public":false}`)
	if status != http.StatusCreated {
		t.Fatalf("create private board returned %d: %s", status, body)
	}
	var board struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatal(err)
	}
	if status, body := do(http.MethodPatch, "/api/v1/boards/"+strconv.FormatInt(board.ID, 10), `{"name":"Renamed Board"}`); status != http.StatusNoContent {
		t.Fatalf("partial board patch returned %d: %s", status, body)
	}

	status, body = do(http.MethodPost, "/api/v1/sections", `{"boardId":1,"name":"Private Section","public":false}`)
	if status != http.StatusCreated {
		t.Fatalf("create private section returned %d: %s", status, body)
	}
	var section struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &section); err != nil {
		t.Fatal(err)
	}
	if status, body := do(http.MethodPatch, "/api/v1/sections/"+strconv.FormatInt(section.ID, 10), `{"name":"Renamed Section"}`); status != http.StatusNoContent {
		t.Fatalf("partial section patch returned %d: %s", status, body)
	}

	status, body = do(http.MethodPost, "/api/v1/items", `{"boardId":1,"sectionId":1,"kind":"app","name":"Private App","url":"https://private.example.com","public":false}`)
	if status != http.StatusCreated {
		t.Fatalf("create private item returned %d: %s", status, body)
	}
	var item struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &item); err != nil {
		t.Fatal(err)
	}
	if status, body := do(http.MethodPatch, "/api/v1/items/"+strconv.FormatInt(item.ID, 10), `{"name":"Renamed App"}`); status != http.StatusNoContent {
		t.Fatalf("partial item patch returned %d: %s", status, body)
	}

	anonymous, err := http.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	anonymousBody, _ := io.ReadAll(anonymous.Body)
	anonymous.Body.Close()
	for _, leaked := range []string{"Renamed Board", "Renamed Section", "Renamed App"} {
		if strings.Contains(string(anonymousBody), leaked) {
			t.Fatalf("partial PATCH exposed private content %q", leaked)
		}
	}
}

func TestInvalidReferencesReturn400(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	client, csrf := setupAdminClient(t, ts)

	do := func(method, path, body string) int {
		request, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", csrf)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		return response.StatusCode
	}

	// Board 2 does not exist yet; section 1 belongs to board 1.
	if status := do(http.MethodPost, "/api/v1/items", `{"boardId":2,"sectionId":1,"kind":"app","name":"Bad","url":"https://bad.example.com"}`); status != http.StatusBadRequest {
		t.Fatalf("mismatched item reference returned %d", status)
	}
	if status := do(http.MethodPost, "/api/v1/items", `{"boardId":1,"sectionId":99999,"kind":"app","name":"Bad","url":"https://bad.example.com"}`); status != http.StatusBadRequest {
		t.Fatalf("missing section returned %d", status)
	}
	if status := do(http.MethodPost, "/api/v1/sections", `{"boardId":99999,"name":"Orphan"}`); status != http.StatusBadRequest {
		t.Fatalf("missing board returned %d", status)
	}
}

func TestSettingsPatchMergesNestedFields(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	client, csrf := setupAdminClient(t, ts)

	patch := func(body string) {
		request, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/settings", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", csrf)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("settings patch returned %d", response.StatusCode)
		}
	}

	patch(`{"branding":{"name":"New Name","description":"Keep me","logo":"logo"},"theme":{"variables":{"font":"Example","shadow":"none"}}}`)
	patch(`{"branding":{"name":"Newer Name"},"theme":{"variables":{"font":"Example 2"}}}`)

	bootstrap, err := client.Get(ts.URL + "/api/v1/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	defer bootstrap.Body.Close()
	var response bootstrapResponse
	if err := json.NewDecoder(bootstrap.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Config.Branding.Name != "Newer Name" || response.Config.Branding.Description != "Keep me" || response.Config.Branding.Logo != "logo" {
		t.Fatalf("partial branding patch replaced sibling fields: %+v", response.Config.Branding)
	}
	if response.Config.Theme.Variables["font"] != "Example 2" {
		t.Fatalf("theme variables were not updated: %+v", response.Config.Theme.Variables)
	}
	if _, ok := response.Config.Theme.Variables["shadow"]; ok {
		t.Fatalf("removed theme variable survived a patch: %+v", response.Config.Theme.Variables)
	}
}

func TestSettingsPatchReplacesListsWithoutStaleEntries(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	client, csrf := setupAdminClient(t, ts)

	patch := func(body string) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/settings", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", csrf)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			data, _ := io.ReadAll(response.Body)
			t.Fatalf("settings patch returned %d: %s", response.StatusCode, data)
		}
	}
	settings := func() config.Config {
		t.Helper()
		response, err := client.Get(ts.URL + "/api/v1/admin/settings")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("admin settings returned %d", response.StatusCode)
		}
		var payload struct {
			Settings config.Config `json:"settings"`
		}
		if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		return payload.Settings
	}

	patch(`{
		"branding":{"name":"Initial","description":"Keep description","logo":"keep-logo"},
		"theme":{"preset":"nord","variables":{"accent":"red","shadow":"none"}},
		"layout":{"showHero":true,"showSearch":false,"showClock":true,"showWeather":false},
		"search":{"providers":[
			{"name":"Alpha","prefix":"/a","url":"https://alpha.example/search?q=%s"},
			{"name":"Beta","prefix":"/b","url":"https://beta.example/search?q=%s"}
		]},
		"weather":{"enabled":true,"location":"Lisbon","units":"metric"},
		"widgets":{
			"prometheus":{"enabled":true,"url":"https://prom.example","title":"Prom","queries":[
				{"label":"CPU","query":"up","unit":"percent"},
				{"label":"Memory","query":"mem","unit":"bytes"}
			]},
			"kubernetes":{"enabled":false,"namespaces":["default","prod"]}
		},
		"discovery":{"kubernetes":{"namespaces":["ns-a","ns-b"]}}
	}`)
	before := settings()

	patch(`{
		"search":{"providers":[{"name":"Gamma","prefix":"/g","url":"https://gamma.example/?q=%s"}]},
		"widgets":{
			"prometheus":{"queries":[{"label":"CPU only","query":"cpu_usage"}]},
			"kubernetes":{"namespaces":["only-ns"]}
		},
		"discovery":{"kubernetes":{"namespaces":["one-ns"]}}
	}`)
	after := settings()

	if len(after.Search.Providers) != 1 || after.Search.Providers[0].Name != "Gamma" {
		t.Fatalf("search providers were not replaced: %+v", after.Search.Providers)
	}
	if after.Widgets.Prometheus == nil {
		t.Fatal("prometheus widget disappeared")
	}
	queries := after.Widgets.Prometheus.Queries
	if len(queries) != 1 || queries[0].Label != "CPU only" || queries[0].Query != "cpu_usage" {
		t.Fatalf("prometheus queries were not replaced: %+v", queries)
	}
	if queries[0].Unit != "" {
		t.Fatalf("omitted query unit inherited stale value %q", queries[0].Unit)
	}
	if after.Widgets.Prometheus.URL != "https://prom.example" || after.Widgets.Prometheus.Title != "Prom" || !after.Widgets.Prometheus.Enabled {
		t.Fatalf("partial prometheus patch lost sibling fields: %+v", after.Widgets.Prometheus)
	}
	if after.Widgets.Kubernetes == nil || !reflect.DeepEqual(after.Widgets.Kubernetes.Namespaces, []string{"only-ns"}) {
		t.Fatalf("widget kubernetes namespaces were not replaced: %+v", after.Widgets.Kubernetes)
	}
	if !reflect.DeepEqual(after.Discovery.Kubernetes.Namespaces, []string{"one-ns"}) {
		t.Fatalf("discovery kubernetes namespaces were not replaced: %+v", after.Discovery.Kubernetes.Namespaces)
	}
	if after.Discovery.Kubernetes.IntervalSeconds != before.Discovery.Kubernetes.IntervalSeconds {
		t.Fatalf("partial discovery patch lost interval: %+v", after.Discovery.Kubernetes)
	}
	if after.Branding != before.Branding || !reflect.DeepEqual(after.Theme, before.Theme) || after.Layout != before.Layout ||
		after.Weather != before.Weather || after.Status != before.Status || after.Icons != before.Icons {
		t.Fatalf("omitted settings categories changed: before=%+v after=%+v", before, after)
	}

	// Nested object patches must still preserve sibling fields.
	patch(`{"widgets":{"prometheus":{"title":"Renamed"}}}`)
	renamed := settings()
	if renamed.Widgets.Prometheus == nil || renamed.Widgets.Prometheus.Title != "Renamed" ||
		renamed.Widgets.Prometheus.URL != "https://prom.example" ||
		len(renamed.Widgets.Prometheus.Queries) != 1 ||
		renamed.Widgets.Kubernetes == nil ||
		!reflect.DeepEqual(renamed.Widgets.Kubernetes.Namespaces, []string{"only-ns"}) {
		t.Fatalf("nested widget patch did not merge correctly: %+v", renamed.Widgets)
	}

	patch(`{
		"search":{"providers":[]},
		"widgets":{
			"prometheus":{"enabled":false,"queries":[]},
			"kubernetes":{"namespaces":[]}
		},
		"discovery":{"kubernetes":{"namespaces":[]}}
	}`)
	cleared := settings()
	if len(cleared.Search.Providers) != 0 {
		t.Fatalf("empty search providers did not clear list: %+v", cleared.Search.Providers)
	}
	if cleared.Widgets.Prometheus == nil || len(cleared.Widgets.Prometheus.Queries) != 0 {
		t.Fatalf("empty prometheus queries did not clear list: %+v", cleared.Widgets.Prometheus)
	}
	if cleared.Widgets.Kubernetes == nil || len(cleared.Widgets.Kubernetes.Namespaces) != 0 {
		t.Fatalf("empty widget kubernetes namespaces did not clear list: %+v", cleared.Widgets.Kubernetes)
	}
	if len(cleared.Discovery.Kubernetes.Namespaces) != 0 {
		t.Fatalf("empty discovery kubernetes namespaces did not clear list: %+v", cleared.Discovery.Kubernetes.Namespaces)
	}
	if cleared.Branding != before.Branding || !reflect.DeepEqual(cleared.Theme, before.Theme) || cleared.Layout != before.Layout ||
		cleared.Weather != before.Weather || cleared.Status != before.Status || cleared.Icons != before.Icons {
		t.Fatalf("omitted settings categories changed after list clearing: before=%+v after=%+v", before, cleared)
	}
}

func TestCustomCSSSupportsBoardOverrides(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	ctx := context.Background()
	themeJSON, _ := json.Marshal(config.Theme{CustomCSS: ".home-only { color: red; }"})
	if _, err := app.DB.ExecContext(ctx, `UPDATE boards SET theme_json = ? WHERE id = 1`, string(themeJSON)); err != nil {
		t.Fatal(err)
	}
	privateID, err := store.CreateBoard(ctx, app.DB, "private-css", "Private CSS", false)
	if err != nil {
		t.Fatal(err)
	}
	privateTheme, _ := json.Marshal(config.Theme{CustomCSS: ".private-only { color: blue; }"})
	if _, err := app.DB.ExecContext(ctx, `UPDATE boards SET theme_json = ? WHERE id = ?`, string(privateTheme), privateID); err != nil {
		t.Fatal(err)
	}
	if err := app.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	response, err := http.Get(ts.URL + "/custom.css?board=home")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(body), ".home-only") {
		t.Fatalf("public board custom CSS missing: %s", body)
	}

	response, err = http.Get(ts.URL + "/custom.css?board=private-css")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if strings.Contains(string(body), ".private-only") {
		t.Fatalf("private board custom CSS leaked to anonymous caller: %s", body)
	}
}

func TestMetricsAreNotCached(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	response, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("metrics response may be cached: %q", response.Header.Get("Cache-Control"))
	}
}

func TestAnonymousSSEReceivesConfigNotifications(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)

	// Consume the initial status event.
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	app.Events.Publish("config", map[string]any{"loadedAt": time.Now().UTC(), "error": false})
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, `"type":"config"`) {
			return
		}
	}
}

func TestChangePasswordRotatesCredentialsAndInvalidatesSessions(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	jar1, _ := cookiejar.New(nil)
	client1 := &http.Client{Jar: jar1}
	setup, err := client1.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"first-pass-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var setupResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(setup.Body).Decode(&setupResponse); err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()

	jar2, _ := cookiejar.New(nil)
	client2 := &http.Client{Jar: jar2}
	login, err := client2.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewBufferString(`{"password":"first-pass-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var loginResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(login.Body).Decode(&loginResponse); err != nil {
		t.Fatal(err)
	}
	login.Body.Close()

	adminSettings := func(client *http.Client) int {
		response, err := client.Get(ts.URL + "/api/v1/admin/settings")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := adminSettings(client1); status != http.StatusOK {
		t.Fatalf("old session should work before password change, got %d", status)
	}
	if status := adminSettings(client2); status != http.StatusOK {
		t.Fatalf("second session should work before password change, got %d", status)
	}

	changePassword := func(client *http.Client, csrf, current, next string) *http.Response {
		body, _ := json.Marshal(map[string]string{"currentPassword": current, "newPassword": next})
		request, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/password", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			request.Header.Set("X-CSRF-Token", csrf)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	response := changePassword(client2, loginResponse.CSRF, "wrong-current", "second-pass-456")
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong current password returned %d", response.StatusCode)
	}
	if status := adminSettings(client1); status != http.StatusOK {
		t.Fatalf("failed password change invalidated session, got %d", status)
	}

	response = changePassword(client2, "", "first-pass-123", "second-pass-456")
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF on password change returned %d", response.StatusCode)
	}
	response = changePassword(client2, loginResponse.CSRF, "first-pass-123", "short")
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("weak new password returned %d", response.StatusCode)
	}

	response = changePassword(client2, loginResponse.CSRF, "first-pass-123", "second-pass-456")
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("password change returned %d", response.StatusCode)
	}
	if status := adminSettings(client1); status != http.StatusUnauthorized {
		t.Fatalf("old session survived password change: %d", status)
	}
	if status := adminSettings(client2); status != http.StatusUnauthorized {
		t.Fatalf("changed session survived password change: %d", status)
	}

	oldLogin, err := client2.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewBufferString(`{"password":"first-pass-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	oldLogin.Body.Close()
	if oldLogin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password login returned %d", oldLogin.StatusCode)
	}
	newLogin, err := client2.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewBufferString(`{"password":"second-pass-456"}`))
	if err != nil {
		t.Fatal(err)
	}
	var newLoginResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(newLogin.Body).Decode(&newLoginResponse); err != nil {
		t.Fatal(err)
	}
	newLogin.Body.Close()
	if newLogin.StatusCode != http.StatusOK || newLoginResponse.CSRF == "" {
		t.Fatalf("new password login returned %d", newLogin.StatusCode)
	}
	if status := adminSettings(client2); status != http.StatusOK {
		t.Fatalf("new session after password change returned %d", status)
	}
}

func TestLogoutAllInvalidatesEverySession(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	jar1, _ := cookiejar.New(nil)
	client1 := &http.Client{Jar: jar1}
	setup, err := client1.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	var setupResponse struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(setup.Body).Decode(&setupResponse); err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()

	jar2, _ := cookiejar.New(nil)
	client2 := &http.Client{Jar: jar2}
	login, err := client2.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()

	logoutAll, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/logout-all", nil)
	logoutAll.Header.Set("X-CSRF-Token", setupResponse.CSRF)
	response, err := client1.Do(logoutAll)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("logout-all returned %d", response.StatusCode)
	}
	for name, client := range map[string]*http.Client{"first": client1, "second": client2} {
		check, err := client.Get(ts.URL + "/api/v1/admin/settings")
		if err != nil {
			t.Fatal(err)
		}
		check.Body.Close()
		if check.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s session survived logout-all: %d", name, check.StatusCode)
		}
	}
	newLogin, err := client1.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	newLogin.Body.Close()
	if newLogin.StatusCode != http.StatusOK {
		t.Fatalf("login after logout-all returned %d", newLogin.StatusCode)
	}
	check, err := client1.Get(ts.URL + "/api/v1/admin/settings")
	if err != nil {
		t.Fatal(err)
	}
	check.Body.Close()
	if check.StatusCode != http.StatusOK {
		t.Fatalf("new session after logout-all returned %d", check.StatusCode)
	}
}

func TestIconVisibilityFiltersPrivateAndCustomIcons(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	ctx := context.Background()

	const svg = `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h1v1z"/></svg>`
	var hitsMu sync.Mutex
	hits := map[string]int{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".svg")
		hitsMu.Lock()
		hits[name]++
		hitsMu.Unlock()
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, svg)
	}))
	defer upstream.Close()
	app.Icons.SetBaseURL(upstream.URL)

	publicCustom, err := app.Icons.Upload(ctx, "public.svg", strings.NewReader(svg))
	if err != nil {
		t.Fatal(err)
	}
	privateCustom, err := app.Icons.Upload(ctx, "private.svg", strings.NewReader(svg))
	if err != nil {
		t.Fatal(err)
	}

	createItem := func(boardID, sectionID int64, name, icon string, public, hidden bool) {
		t.Helper()
		if _, err := store.CreateItem(ctx, app.DB, store.ItemInput{
			BoardID: boardID, SectionID: sectionID, Kind: "app", Name: name,
			URL:  "https://" + strings.ToLower(strings.ReplaceAll(name, " ", "-")) + ".example",
			Icon: icon, Public: public, Hidden: hidden, CheckEnabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	createItem(1, 1, "Public", "public-icon", true, false)
	createItem(1, 1, "Private", "private-icon", false, false)
	createItem(1, 1, "Hidden", "hidden-icon", true, true)
	createItem(1, 1, "Public Custom", publicCustom, true, false)
	createItem(1, 1, "Private Custom", privateCustom, false, false)

	privateSection, err := store.CreateSection(ctx, app.DB, 1, "Private section", false, false)
	if err != nil {
		t.Fatal(err)
	}
	createItem(1, privateSection, "Private Section Item", "private-section-icon", true, false)

	privateBoard, err := store.CreateBoard(ctx, app.DB, "private-board", "Private board", false)
	if err != nil {
		t.Fatal(err)
	}
	privateBoardSection, err := store.CreateSection(ctx, app.DB, privateBoard, "Apps", true, false)
	if err != nil {
		t.Fatal(err)
	}
	createItem(privateBoard, privateBoardSection, "Private Board Item", "private-board-icon", true, false)

	if err := app.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	server := New(app, "127.0.0.1:0", "", time.Second)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	admin := &http.Client{Jar: jar}
	setup, err := admin.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()
	if setup.StatusCode != http.StatusCreated {
		t.Fatalf("admin setup returned %d", setup.StatusCode)
	}

	get := func(client *http.Client, name string, want int) {
		t.Helper()
		response, err := client.Get(ts.URL + "/icons/" + name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("GET /icons/%s returned %d, want %d", name, response.StatusCode, want)
		}
		if cache := response.Header.Get("Cache-Control"); want == http.StatusOK && !strings.HasPrefix(cache, "private,") {
			t.Fatalf("GET /icons/%s allows shared caching: %q", name, cache)
		}
	}
	hitCount := func(name string) int {
		hitsMu.Lock()
		defer hitsMu.Unlock()
		return hits[name]
	}

	anonymous := &http.Client{}
	get(anonymous, "public-icon", http.StatusOK)
	get(anonymous, "public-icon", http.StatusOK)
	if got := hitCount("public-icon"); got != 1 {
		t.Fatalf("cached public icon fetched upstream %d times", got)
	}
	get(anonymous, "immich", http.StatusOK)
	get(anonymous, publicCustom, http.StatusOK)

	for _, name := range []string{"private-icon", "hidden-icon", "private-section-icon", "private-board-icon"} {
		get(anonymous, name, http.StatusNotFound)
		if got := hitCount(name); got != 0 {
			t.Fatalf("anonymous request fetched private upstream icon %q %d times", name, got)
		}
	}
	get(anonymous, privateCustom, http.StatusNotFound)

	get(admin, "private-icon", http.StatusOK)
	if got := hitCount("private-icon"); got != 1 {
		t.Fatalf("admin request fetched private icon %d times", got)
	}
	get(admin, privateCustom, http.StatusOK)

	// The private icon is now cached in SQLite, but anonymous requests must
	// still not be able to read it from the database.
	get(anonymous, "private-icon", http.StatusNotFound)
	if got := hitCount("private-icon"); got != 1 {
		t.Fatalf("anonymous request triggered another fetch of cached private icon: %d", got)
	}
}

func TestHSTSOnlyCoversTheDashboardHost(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	handler := New(app, "127.0.0.1:0", "", time.Second).Handler()
	header := func(proto string) string {
		request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		if proto != "" {
			request.Header.Set("X-Forwarded-Proto", proto)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Header().Get("Strict-Transport-Security")
	}
	if got := header(""); got != "" {
		t.Fatalf("plain HTTP response sets HSTS: %q", got)
	}
	if got := header("https"); got != "max-age=31536000" {
		t.Fatalf("unexpected HSTS policy: %q", got)
	}
}

func TestIconListIncludesUploadsOnlyForAdmins(t *testing.T) {
	app, cleanup := testApp(t)
	defer cleanup()
	upload, err := app.Icons.Upload(context.Background(), "mine.svg", strings.NewReader(`<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h1v1z"/></svg>`))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(New(app, "127.0.0.1:0", "", time.Second).Handler())
	defer ts.Close()

	type iconList struct{ Icons, Uploads, Catalog []string }
	list := func(client *http.Client) iconList {
		t.Helper()
		response, err := client.Get(ts.URL + "/api/v1/icons")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var got iconList
		if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	if got := list(&http.Client{}); len(got.Icons) == 0 || got.Uploads != nil || got.Catalog != nil {
		t.Fatalf("anonymous list has %d icons, uploads %v, %d catalog names", len(got.Icons), got.Uploads, len(got.Catalog))
	}

	jar, _ := cookiejar.New(nil)
	admin := &http.Client{Jar: jar}
	setup, err := admin.Post(ts.URL+"/api/v1/auth/setup", "application/json", bytes.NewBufferString(`{"password":"testpass123"}`))
	if err != nil {
		t.Fatal(err)
	}
	setup.Body.Close()
	if got := list(admin); len(got.Uploads) != 1 || got.Uploads[0] != upload || len(got.Catalog) <= len(got.Icons) {
		t.Fatalf("admin list has uploads %v, %d catalog names", got.Uploads, len(got.Catalog))
	}
}
