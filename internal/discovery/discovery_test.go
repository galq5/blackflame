package discovery

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/galq/blackflame/internal/config"
	"github.com/galq/blackflame/internal/metrics"
	"github.com/galq/blackflame/internal/store"
)

func TestDiscoverDockerLabels(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]dockerContainer{{
			ID:    "container-1",
			Names: []string{"/immich"},
			Labels: map[string]string{
				"blackflame.enable": "true",
				"blackflame.name":   "Immich;Photos",
				"blackflame.url":    "https://photos.example.com;https://photos2.example.com",
				"blackflame.icon":   "immich;photoprism",
				"blackflame.group":  "Media",
			},
		}, {
			ID:    "container-2",
			Names: []string{"/ignored"},
			Labels: map[string]string{
				"flame.type": "application",
				"flame.name": "Legacy",
				"flame.url":  "https://legacy.example.com",
			},
		}})
	})}
	go server.Serve(listener)
	defer server.Close()

	items, err := discoverDocker(context.Background(), socket)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %+v", items)
	}
	if items[0].Name != "Immich" || items[0].Group != "Media" || items[0].Source != config.SourceDocker {
		t.Fatalf("unexpected first item: %+v", items[0])
	}
	if items[2].Name != "Legacy" || items[2].URL != "https://legacy.example.com" {
		t.Fatalf("unexpected legacy item: %+v", items[2])
	}
	if items[0].ExternalID != "immich:0" || items[1].ExternalID != "immich:1" || items[2].ExternalID != "ignored:0" {
		t.Fatalf("unexpected external IDs: %+v", items)
	}
}

func TestDockerExternalIDUsesContainerNameAcrossRecreation(t *testing.T) {
	labels := map[string]string{
		"blackflame.enable": "true",
		"blackflame.url":    "https://photos.example.com;https://photos2.example.com",
	}
	before := dockerItems(dockerContainer{ID: "old-container-id", Names: []string{"/immich"}, Labels: labels})
	after := dockerItems(dockerContainer{ID: "new-container-id", Names: []string{"/immich"}, Labels: labels})
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("expected two items for each container: before=%+v after=%+v", before, after)
	}
	for i := range before {
		if before[i].ExternalID != after[i].ExternalID {
			t.Fatalf("recreated container changed external ID: %q != %q", before[i].ExternalID, after[i].ExternalID)
		}
	}
	if before[0].ExternalID != "immich:0" || before[1].ExternalID != "immich:1" {
		t.Fatalf("unexpected external IDs: %+v", before)
	}
	// Older releases stored "<container ID>:<index>"; the store adopts those rows.
	if before[0].LegacyExternalID != "old-container-id:0" || before[1].LegacyExternalID != "old-container-id:1" {
		t.Fatalf("unexpected legacy external IDs: %+v", before)
	}
}

func TestDockerExternalIDFallsBackToContainerIDWithoutName(t *testing.T) {
	items := dockerItems(dockerContainer{
		ID: "container-id",
		Labels: map[string]string{
			"blackflame.enable": "true",
			"blackflame.url":    "https://example.com",
		},
	})
	if len(items) != 1 || items[0].ExternalID != "container-id:0" {
		t.Fatalf("expected ID-based fallback key, got %+v", items)
	}
}

func TestDockerRecreationPreservesEditedOverride(t *testing.T) {
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "docker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	labels := map[string]string{
		"blackflame.enable": "true",
		"blackflame.url":    "https://photos.example.com",
	}
	before := dockerItems(dockerContainer{ID: "old-container-id", Names: []string{"/immich"}, Labels: labels})
	if _, err := store.UpsertDiscovered(ctx, db, config.SourceDocker, before); err != nil {
		t.Fatal(err)
	}

	var boardID, sectionID, itemID int64
	if err := db.QueryRowContext(ctx, `
		SELECT board_id, section_id, id FROM items
		WHERE source = ? AND external_id = ?`, config.SourceDocker, "immich:0").Scan(&boardID, &sectionID, &itemID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateItem(ctx, db, itemID, store.ItemInput{
		BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "My Immich",
		URL: "https://photos.example.com", Public: true, CheckEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO status_latest(item_key, up, status_code, latency_ms, checked_at)
		VALUES (?, 1, 200, 10, '2026-01-02T03:04:05Z')`,
		"discovered:"+config.SourceDocker+":immich:0"); err != nil {
		t.Fatal(err)
	}

	after := dockerItems(dockerContainer{ID: "new-container-id", Names: []string{"/immich"}, Labels: labels})
	if _, err := store.UpsertDiscovered(ctx, db, config.SourceDocker, after); err != nil {
		t.Fatal(err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM items
		WHERE source = ? AND external_id = ?`, config.SourceDocker, "immich:0").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("recreated container left %d items for immich:0, want 1", count)
	}
	var name string
	var override int
	if err := db.QueryRowContext(ctx, `
		SELECT name, is_override FROM items WHERE id = ?`, itemID).Scan(&name, &override); err != nil {
		t.Fatal(err)
	}
	if name != "My Immich" || override != 1 {
		t.Fatalf("edited override did not survive recreation: name=%q override=%d", name, override)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM status_latest
		WHERE item_key = ?`, "discovered:"+config.SourceDocker+":immich:0").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("recreation deleted the surviving item's status row")
	}
}

func TestWildcardIngressHostIsSkipped(t *testing.T) {
	var ing ingress
	if err := json.Unmarshal([]byte(`{
		"metadata": {"name": "wildcard", "namespace": "default", "annotations": {"blackflame.dev/type": "application"}},
		"spec": {"rules": [{"host": "*.example.com", "http": {"paths": [{"path": "/"}]}}]}
	}`), &ing); err != nil {
		t.Fatal(err)
	}
	if items := ingressItems(ing, ""); len(items) != 0 {
		t.Fatalf("wildcard ingress should be skipped: %+v", items)
	}
}

func TestDiscoverKubernetesIngress(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/networking.k8s.io/v1/ingresses":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{map[string]any{
					"metadata": map[string]any{
						"name":      "photos",
						"namespace": "media",
						"annotations": map[string]string{
							"flame.pawelmalak/type": "application",
							"flame.pawelmalak/name": "Photos",
							"flame.pawelmalak/icon": "immich",
						},
					},
					"spec": map[string]any{
						"tls": []any{map[string]any{"hosts": []string{"photos.example.com"}}},
						"rules": []any{map[string]any{
							"host": "photos.example.com",
							"http": map[string]any{"paths": []any{map[string]any{"path": "/"}}},
						}},
					},
				}},
			})
		case "/apis/gateway.networking.k8s.io/v1/httproutes":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cert := server.Certificate()
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("test-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	items, err := discoverKubernetes(context.Background(), config.KubernetesDiscovery{
		Enabled:         true,
		IntervalSeconds: 30,
		API:             server.URL,
		TokenFile:       tokenPath,
		CAFile:          caPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %+v", items)
	}
	item := items[0]
	if item.Name != "Photos" || item.URL != "https://photos.example.com/" || item.Group != "media" {
		t.Fatalf("unexpected ingress item: %+v", item)
	}
	if item.Source != config.SourceKubernetes {
		t.Fatalf("unexpected source: %+v", item)
	}
}

type captureSink struct {
	calls   int
	items   []config.DiscoveredItem
	keep    []string
	changed bool
	err     error
}

func (s *captureSink) UpsertDiscovered(_ context.Context, _ string, items []config.DiscoveredItem, keepPrefixes ...string) (bool, error) {
	s.calls++
	s.items = items
	s.keep = keepPrefixes
	return s.changed, s.err
}

func TestFinishPreservesLastSuccessAndHandlesPartialErrors(t *testing.T) {
	sink := &captureSink{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager := New(sink, logger, metrics.New(), func() *config.Config { return nil }, nil)

	manager.finish(context.Background(), config.SourceDocker, []config.DiscoveredItem{{ExternalID: "one"}}, nil)
	first := manager.Status().Docker
	if first.LastSync.IsZero() || first.Count != 1 || first.Error != "" {
		t.Fatalf("unexpected initial status: %+v", first)
	}

	manager.finish(context.Background(), config.SourceDocker, nil, errors.New("docker unavailable"))
	failed := manager.Status().Docker
	if failed.LastSync != first.LastSync || failed.Count != 1 || failed.Error == "" {
		t.Fatalf("failed sync discarded the last successful state: %+v", failed)
	}
	if sink.calls != 1 {
		t.Fatalf("failed sync should not upsert, calls=%d", sink.calls)
	}

	manager.finish(context.Background(), config.SourceDocker, []config.DiscoveredItem{
		{ExternalID: "two"}, {ExternalID: "three"},
	}, &PartialError{Err: errors.New("httproutes forbidden"), KeepPrefixes: []string{"httproute:"}})
	partial := manager.Status().Docker
	if partial.Count != 2 || partial.Error == "" || partial.LastSync.IsZero() {
		t.Fatalf("partial sync did not persist items or report the error: %+v", partial)
	}
	if sink.calls != 2 {
		t.Fatalf("partial sync should upsert items, calls=%d", sink.calls)
	}
	if len(sink.keep) != 1 || sink.keep[0] != "httproute:" {
		t.Fatalf("partial sync did not protect unreadable items: %v", sink.keep)
	}
}

func TestFinishNotifiesOnlyWhenRowsChanged(t *testing.T) {
	sink := &captureSink{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	notifications := 0
	manager := New(sink, logger, metrics.New(), func() *config.Config { return nil }, func(context.Context) {
		notifications++
	})

	manager.finish(context.Background(), config.SourceDocker, []config.DiscoveredItem{{ExternalID: "one"}}, nil)
	if notifications != 0 {
		t.Fatalf("no-change sync notified %d time(s)", notifications)
	}
	status := manager.Status().Docker
	if status.LastSync.IsZero() || status.Count != 1 || status.Error != "" {
		t.Fatalf("no-change sync did not update status: %+v", status)
	}

	sink.changed = true
	manager.finish(context.Background(), config.SourceDocker, []config.DiscoveredItem{{ExternalID: "two"}}, nil)
	if notifications != 1 {
		t.Fatalf("changed sync notified %d time(s), want 1", notifications)
	}

	sink.changed = true
	sink.err = errors.New("write failed")
	manager.finish(context.Background(), config.SourceDocker, []config.DiscoveredItem{{ExternalID: "three"}}, nil)
	if notifications != 1 {
		t.Fatalf("failed sync notified %d time(s), want 1", notifications)
	}
}

func TestSyncSourceStateNotifiesOnlyWhenCleanupChanges(t *testing.T) {
	sink := &captureSink{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	notifications := 0
	manager := New(sink, logger, metrics.New(), func() *config.Config { return nil }, func(context.Context) {
		notifications++
	})

	manager.syncSourceState(context.Background(), config.SourceDocker, false)
	if sink.calls != 1 || notifications != 0 {
		t.Fatalf("no-change cleanup calls=%d notifications=%d, want 1/0", sink.calls, notifications)
	}
	manager.syncSourceState(context.Background(), config.SourceDocker, false)
	if sink.calls != 1 {
		t.Fatalf("disabled source cleanup repeated: calls=%d", sink.calls)
	}

	manager.syncSourceState(context.Background(), config.SourceDocker, true)
	sink.changed = true
	manager.syncSourceState(context.Background(), config.SourceDocker, false)
	if sink.calls != 2 || notifications != 1 {
		t.Fatalf("changed cleanup calls=%d notifications=%d, want 2/1", sink.calls, notifications)
	}
}

func TestHTTPRouteForbiddenKeepsIngressItems(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/networking.k8s.io/v1/ingresses":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{map[string]any{
					"metadata": map[string]any{
						"name": "photos", "namespace": "media",
						"annotations": map[string]string{"blackflame.dev/type": "application"},
					},
					"spec": map[string]any{"rules": []any{map[string]any{
						"host": "photos.example.com",
						"http": map[string]any{"paths": []any{map[string]any{"path": "/"}}},
					}}},
				}},
			})
		case "/apis/gateway.networking.k8s.io/v1/httproutes":
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	items, err := discoverKubernetes(context.Background(), config.KubernetesDiscovery{Enabled: true, API: server.URL})
	var partial *PartialError
	if !errors.As(err, &partial) {
		t.Fatalf("expected a partial error, got %v", err)
	}
	if len(items) != 1 || items[0].Name != "photos" {
		t.Fatalf("ingress items were discarded: %+v", items)
	}
	if len(partial.KeepPrefixes) != 1 || partial.KeepPrefixes[0] != httpRouteIDPrefix {
		t.Fatalf("known HTTPRoute items are not protected: %v", partial.KeepPrefixes)
	}
}
