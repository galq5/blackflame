package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/galq/blackflame/internal/config"
)

func testDB(t *testing.T) (*sql.DB, func()) {
	t.Helper()
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	ctx := context.Background()
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := EnsureDefaults(ctx, db); err != nil {
		t.Fatalf("EnsureDefaults: %v", err)
	}
	return db, func() { db.Close() }
}

func TestMigrateAndLoadDefaults(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	cfgStore, err := NewSQLiteStore(ctx, db)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	snapshot := cfgStore.Snapshot()
	if snapshot.Config == nil {
		t.Fatal("expected config")
	}
	if len(snapshot.Config.Boards) != 1 || snapshot.Config.Boards[0].Slug != "home" {
		t.Fatalf("unexpected boards: %+v", snapshot.Config.Boards)
	}
	if len(snapshot.Config.Boards[0].Sections) != 2 {
		t.Fatalf("unexpected sections: %+v", snapshot.Config.Boards[0].Sections)
	}
}

func TestCRUDAndReorder(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	cfgStore, err := NewSQLiteStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	boardID, err := CreateBoard(ctx, db, "work", "Work", true)
	if err != nil {
		t.Fatal(err)
	}
	sectionID, err := CreateSection(ctx, db, boardID, "Apps", true, false)
	if err != nil {
		t.Fatal(err)
	}
	first, err := CreateItem(ctx, db, ItemInput{BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "First", URL: "https://first.example", Public: true, CheckEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := CreateItem(ctx, db, ItemInput{BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "Second", URL: "https://second.example", Public: true, CheckEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := ReorderItems(ctx, db, sectionID, []int64{second, first}); err != nil {
		t.Fatal(err)
	}
	home := cfgStore.Snapshot().Config.Boards[0]
	otherSection := home.Sections[0].ID
	otherItem, err := CreateItem(ctx, db, ItemInput{BoardID: home.ID, SectionID: otherSection, Kind: "app", Name: "Other", URL: "https://other.example", Public: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][]int64{{first, otherItem}, {first, first}, {first}} {
		if err := ReorderItems(ctx, db, sectionID, ids); err == nil {
			t.Fatalf("accepted invalid item order: %v", ids)
		}
	}
	if err := ReorderSections(ctx, db, boardID, []int64{otherSection}); err == nil {
		t.Fatal("moved a section across boards")
	}
	if err := cfgStore.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	var items []config.Item
	for _, board := range cfgStore.Snapshot().Config.Boards {
		if board.Slug != "work" {
			continue
		}
		for _, section := range board.Sections {
			items = append(items, section.Items...)
		}
	}
	if len(items) != 2 || items[0].Name != "Second" {
		t.Fatalf("unexpected item order: %+v", items)
	}
}

func TestForeignKeysCascade(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	boardID, err := CreateBoard(ctx, db, "cascade", "Cascade", true)
	if err != nil {
		t.Fatal(err)
	}
	sectionID, err := CreateSection(ctx, db, boardID, "Apps", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateItem(ctx, db, ItemInput{BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "Item", URL: "https://example.com", Public: true, CheckEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteSection(ctx, db, sectionID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE section_id = ?`, sectionID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("foreign key cascade did not delete items: %d remain", count)
	}
}

func TestDiscoveryUpsertAndOverride(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{{
		Source:     config.SourceDocker,
		ExternalID: "abc:0",
		Name:       "Discovered",
		URL:        "https://discovered.example",
		Icon:       "docker",
		Group:      "Docker",
	}}); err != nil {
		t.Fatal(err)
	}
	cfgStore, err := NewSQLiteStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	var discovered *config.Item
	var boardID, sectionID int64
	for _, board := range cfgStore.Snapshot().Config.Boards {
		for _, section := range board.Sections {
			for i := range section.Items {
				if section.Items[i].ExternalID == "abc:0" {
					discovered = &section.Items[i]
					boardID = board.ID
					sectionID = section.ID
				}
			}
		}
	}
	if discovered == nil || discovered.Source != config.SourceDocker {
		t.Fatalf("discovered item missing: %+v", discovered)
	}
	if err := UpdateItem(ctx, db, discovered.ID, ItemInput{
		BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "Renamed",
		URL: discovered.URL, Public: true, CheckEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{{
		Source:     config.SourceDocker,
		ExternalID: "abc:0",
		Name:       "Discovery Name",
		URL:        discovered.URL,
		Icon:       "docker",
		Group:      "Docker",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	for _, board := range cfgStore.Snapshot().Config.Boards {
		for _, section := range board.Sections {
			for _, item := range section.Items {
				if item.ExternalID == "abc:0" && item.Name != "Renamed" {
					t.Fatalf("override was overwritten: %+v", item)
				}
			}
		}
	}
}

func TestDiscoveryUpsertReportsChanges(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	item := config.DiscoveredItem{
		Source:     config.SourceDocker,
		ExternalID: "abc:0",
		Name:       "Discovered",
		URL:        "https://discovered.example",
		Icon:       "docker",
		Group:      "Docker",
	}

	changed, err := UpsertDiscovered(ctx, db, config.SourceDocker, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("empty cleanup reported a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{item})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("insert did not report a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{item})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("unchanged sync reported a change")
	}

	renamed := item
	renamed.Name = "Renamed"
	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{renamed})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("update did not report a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{renamed})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("unchanged sync after update reported a change")
	}

	moved := renamed
	moved.Group = "Media"
	moved.Hidden = true
	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{moved})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("group and visibility update did not report a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{moved})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("unchanged sync after move reported a change")
	}

	var boardID, sectionID, itemID int64
	if err := db.QueryRowContext(ctx,
		`SELECT board_id, section_id, id FROM items WHERE source = ? AND external_id = ?`,
		config.SourceDocker, "abc:0").Scan(&boardID, &sectionID, &itemID); err != nil {
		t.Fatal(err)
	}
	if err := UpdateItem(ctx, db, itemID, ItemInput{
		BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "User name",
		URL: moved.URL, Icon: moved.Icon, Public: true, Hidden: moved.Hidden, CheckEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{moved})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("refreshing an unchanged override group reported a change")
	}

	regrouped := moved
	regrouped.Group = "Media 2"
	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{regrouped})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("override group refresh did not report a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{regrouped})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("unchanged sync after override group refresh reported a change")
	}
}

func TestDiscoveryUpsertReportsStaleCleanup(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	items := []config.DiscoveredItem{
		{Source: config.SourceDocker, ExternalID: "one", Name: "One", URL: "https://one.example", Group: "Docker"},
		{Source: config.SourceDocker, ExternalID: "two", Name: "Two", URL: "https://two.example", Group: "Docker"},
	}
	changed, err := UpsertDiscovered(ctx, db, config.SourceDocker, items)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("insert did not report a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, items[:1])
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("stale cleanup did not report a change")
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE source = ?`, config.SourceDocker).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 item after stale cleanup, got %d", count)
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, items[:1])
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("unchanged sync after stale cleanup reported a change")
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("disabling cleanup did not report a change")
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE source = ?`, config.SourceDocker).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected no items after cleanup, got %d", count)
	}

	changed, err = UpsertDiscovered(ctx, db, config.SourceDocker, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("empty cleanup after deletion reported a change")
	}
}

func TestDiscoveryUpsertCleansStaleStatusRows(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{
		{Source: config.SourceDocker, ExternalID: "immich:0", Name: "Immich", URL: "https://immich.example", Group: "Docker"},
		{Source: config.SourceDocker, ExternalID: "keep:0", Name: "Keep", URL: "https://keep.example", Group: "Docker"},
	}); err != nil {
		t.Fatal(err)
	}
	var boardID, sectionID, keepID int64
	if err := db.QueryRowContext(ctx, `
		SELECT board_id, section_id, id FROM items
		WHERE source = ? AND external_id = ?`, config.SourceDocker, "keep:0").Scan(&boardID, &sectionID, &keepID); err != nil {
		t.Fatal(err)
	}
	if err := UpdateItem(ctx, db, keepID, ItemInput{
		BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "Kept Override",
		URL: "https://keep.example", Public: true, CheckEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	statusKeys := []string{
		"discovered:docker:immich:0",
		"discovered:docker:keep:0",
		"discovered:docker:orphan:0",
		"discovered:docker:new:0",
		"discovered:kubernetes:media/photos:0",
		"item:1",
		"yaml:home:app:foo",
	}
	for _, key := range statusKeys {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO status_latest(item_key, up, status_code, latency_ms, checked_at)
			VALUES (?, 1, 200, 10, '2026-01-02T03:04:05Z')`, key); err != nil {
			t.Fatal(err)
		}
	}

	// immich:0 and the orphan row are stale; the override keeps its key, new
	// items keep theirs, and other sources/manual/YAML keys must be preserved.
	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{
		{Source: config.SourceDocker, ExternalID: "new:0", Name: "New", URL: "https://new.example", Group: "Docker"},
	}); err != nil {
		t.Fatal(err)
	}
	assertStatusKeys(t, db,
		"discovered:docker:keep:0",
		"discovered:docker:new:0",
		"discovered:kubernetes:media/photos:0",
		"item:1",
		"yaml:home:app:foo",
	)

	// An empty discovery run removes non-overridden items and their statuses
	// while leaving the override and unrelated keys intact.
	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, nil); err != nil {
		t.Fatal(err)
	}
	assertStatusKeys(t, db,
		"discovered:docker:keep:0",
		"discovered:kubernetes:media/photos:0",
		"item:1",
		"yaml:home:app:foo",
	)
}

func assertStatusKeys(t *testing.T, db *sql.DB, want ...string) {
	t.Helper()
	rows, err := db.Query(`SELECT item_key FROM status_latest ORDER BY item_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		got = append(got, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("status_latest keys = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("status_latest keys = %v, want %v", got, want)
		}
	}
}

func TestMergeDiscoveredDoesNotMutateBase(t *testing.T) {
	base := config.Default()
	base.Boards = []config.Board{{Slug: "home", Name: "Home", Sections: []config.Section{{Name: "Apps"}}}}
	merged := MergeDiscovered(base, []config.Item{{Name: "Discovered", URL: "https://d.example", Group: "Docker"}})
	if len(base.Boards) != 1 {
		t.Fatal("base boards mutated")
	}
	if len(merged.Boards) != 2 {
		t.Fatalf("expected synthetic discovered board, got %+v", merged.Boards)
	}
}

func TestMergeDiscoveredSkipsDuplicateKeys(t *testing.T) {
	base := config.Default()
	base.Boards = []config.Board{{Slug: "discovered", Name: "Discovered", Sections: []config.Section{{
		Name: "Docker",
		Items: []config.Item{{
			Name: "Existing", URL: "https://d.example", Group: "Docker",
			Source: config.SourceDocker, ExternalID: "abc:0",
		}},
	}}}}
	merged := MergeDiscovered(base, []config.Item{{
		Name: "Runtime", URL: "https://d.example", Group: "Docker",
		Source: config.SourceDocker, ExternalID: "abc:0",
	}})
	items := merged.Boards[0].Sections[0].Items
	if len(items) != 1 || items[0].Name != "Existing" {
		t.Fatalf("duplicate runtime item was appended: %+v", items)
	}
}

func TestDeleteBoardGuards(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	var homeID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM boards WHERE slug = 'home'`).Scan(&homeID); err != nil {
		t.Fatal(err)
	}
	if err := DeleteBoard(ctx, db, homeID); !errors.Is(err, ErrLastBoard) {
		t.Fatalf("expected ErrLastBoard, got %v", err)
	}
	if err := DeleteBoard(ctx, db, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	second, err := CreateBoard(ctx, db, "work", "Work", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteBoard(ctx, db, second); err != nil {
		t.Fatalf("delete with two boards: %v", err)
	}
	if err := DeleteBoard(ctx, db, homeID); !errors.Is(err, ErrLastBoard) {
		t.Fatalf("expected ErrLastBoard for survivor, got %v", err)
	}
}

func TestConcurrentDeleteBoardsKeepsOne(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	var homeID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM boards WHERE slug = 'home'`).Scan(&homeID); err != nil {
		t.Fatal(err)
	}
	second, err := CreateBoard(ctx, db, "work", "Work", true)
	if err != nil {
		t.Fatal(err)
	}

	results := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for index, id := range []int64{homeID, second} {
		go func(index int, id int64) {
			defer wg.Done()
			results[index] = DeleteBoard(ctx, db, id)
		}(index, id)
	}
	wg.Wait()

	succeeded := 0
	for _, err := range results {
		if err == nil {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("expected exactly one successful delete, got %d (%v)", succeeded, results)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM boards`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected one surviving board, got %d", count)
	}
}

func TestItemRequiresMatchingBoard(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	boardA, err := CreateBoard(ctx, db, "board-a", "A", true)
	if err != nil {
		t.Fatal(err)
	}
	boardB, err := CreateBoard(ctx, db, "board-b", "B", true)
	if err != nil {
		t.Fatal(err)
	}
	sectionA, err := CreateSection(ctx, db, boardA, "Apps", true, false)
	if err != nil {
		t.Fatal(err)
	}
	input := ItemInput{BoardID: boardB, SectionID: sectionA, Kind: "app", Name: "Mismatched", URL: "https://m.example", Public: true}
	if _, err := CreateItem(ctx, db, input); err == nil {
		t.Fatal("accepted an item whose section belongs to another board")
	}
	valid := ItemInput{BoardID: boardA, SectionID: sectionA, Kind: "app", Name: "Matched", URL: "https://ok.example", Public: true}
	itemID, err := CreateItem(ctx, db, valid)
	if err != nil {
		t.Fatal(err)
	}
	mismatched := valid
	mismatched.BoardID = boardB
	if err := UpdateItem(ctx, db, itemID, mismatched); err == nil {
		t.Fatal("update accepted a section from another board")
	}
}

func TestLoadDiscoveredItemsKeepsItemConfig(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{{
		Source:     config.SourceDocker,
		ExternalID: "cfg:1",
		Name:       "Configured",
		URL:        "https://cfg.example",
		Icon:       "docker",
		Group:      "Docker",
	}}); err != nil {
		t.Fatal(err)
	}

	var boardID, sectionID, itemID int64
	if err := db.QueryRowContext(ctx, `SELECT board_id, section_id, id FROM items WHERE external_id = 'cfg:1'`).Scan(&boardID, &sectionID, &itemID); err != nil {
		t.Fatal(err)
	}
	if err := UpdateItem(ctx, db, itemID, ItemInput{
		BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "Configured",
		URL: "https://cfg.example", Public: true, CheckEnabled: true,
		Config: map[string]any{"port": 8080},
	}); err != nil {
		t.Fatal(err)
	}

	items, err := LoadDiscoveredItems(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range items {
		if item.ExternalID != "cfg:1" {
			continue
		}
		found = true
		if item.Config == nil {
			t.Fatal("LoadDiscoveredItems dropped the per-item config")
		}
	}
	if !found {
		t.Fatal("discovered item missing from LoadDiscoveredItems")
	}
}

func TestDiscoveryCleanupWithNoItemsDoesNotCreateBoard(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `DELETE FROM boards`); err != nil {
		t.Fatal(err)
	}
	if _, err := UpsertDiscovered(ctx, db, config.SourceDocker, nil); err != nil {
		t.Fatal(err)
	}
	var boards int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM boards`).Scan(&boards); err != nil {
		t.Fatal(err)
	}
	if boards != 0 {
		t.Fatalf("discovery cleanup created %d board(s)", boards)
	}
}

func TestSQLiteFilesAreOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.db")
	db, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s permissions are %o", file, info.Mode().Perm())
		}
	}
}

func TestMigrationDropsWeakEnvironmentSessions(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO sessions(id, csrf, role, created_at, expires_at, credential_fp) VALUES
			('weak', 'c', 'admin', '2026-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 'env:abc'),
			('stored', 'c', 'admin', '2026-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 'stored:abc');
		DELETE FROM goose_db_version WHERE version_id = 3`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var ids string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(id) FROM sessions`).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if ids != "stored" {
		t.Fatalf("sessions after migration: %q, want only the stored-password session", ids)
	}
}

func TestDiscoveryAdoptsLegacyExternalID(t *testing.T) {
	ctx := context.Background()
	legacy := config.DiscoveredItem{ExternalID: "4f1c0123456789ab:0", Name: "Grafana", URL: "https://grafana.example.com", Group: "Docker"}
	current := legacy
	current.ExternalID, current.LegacyExternalID = "grafana:0", legacy.ExternalID

	upsert := func(t *testing.T, db *sql.DB, item config.DiscoveredItem) bool {
		t.Helper()
		changed, err := UpsertDiscovered(ctx, db, config.SourceDocker, []config.DiscoveredItem{item})
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	makePrivate := func(t *testing.T, db *sql.DB) {
		t.Helper()
		var id, boardID, sectionID int64
		if err := db.QueryRowContext(ctx, `SELECT id, board_id, section_id FROM items WHERE external_id = ?`, legacy.ExternalID).Scan(&id, &boardID, &sectionID); err != nil {
			t.Fatal(err)
		}
		if err := UpdateItem(ctx, db, id, ItemInput{
			BoardID: boardID, SectionID: sectionID, Kind: "app", Name: "My Grafana",
			URL: legacy.URL, Public: false, CheckEnabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(t *testing.T, db *sql.DB) string {
		t.Helper()
		var out string
		if err := db.QueryRowContext(ctx, `
			SELECT group_concat(external_id || '|' || name || '|' || is_public || '|' || is_override)
			FROM items WHERE source = ?`, config.SourceDocker).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	t.Run("private override", func(t *testing.T) {
		db, cleanup := testDB(t)
		defer cleanup()
		upsert(t, db, legacy)
		makePrivate(t, db)
		if !upsert(t, db, current) {
			t.Fatal("adoption did not report a change")
		}
		if got := rows(t, db); got != "grafana:0|My Grafana|0|1" {
			t.Fatalf("unexpected rows after upgrade: %s", got)
		}
		if upsert(t, db, current) {
			t.Fatal("second sync reported a change")
		}
	})
	t.Run("public duplicate already created", func(t *testing.T) {
		db, cleanup := testDB(t)
		defer cleanup()
		upsert(t, db, legacy)
		makePrivate(t, db)
		withoutLegacy := current
		withoutLegacy.LegacyExternalID = ""
		upsert(t, db, withoutLegacy)
		upsert(t, db, current)
		if got := rows(t, db); got != "grafana:0|My Grafana|0|1" {
			t.Fatalf("duplicate was not resolved: %s", got)
		}
	})
	t.Run("unedited item", func(t *testing.T) {
		db, cleanup := testDB(t)
		defer cleanup()
		upsert(t, db, legacy)
		upsert(t, db, current)
		if got := rows(t, db); got != "grafana:0|Grafana|1|0" {
			t.Fatalf("unexpected rows after upgrade: %s", got)
		}
	})
}

func TestDiscoveryKeepsItemsBelowUnreadablePrefixes(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	item := func(id string) config.DiscoveredItem {
		return config.DiscoveredItem{ExternalID: id, Name: id, URL: "https://example.com"}
	}
	if _, err := UpsertDiscovered(ctx, db, config.SourceKubernetes, []config.DiscoveredItem{
		item("media/photos:0"), item("media/old:0"), item("httproute:media/films:0"),
	}); err != nil {
		t.Fatal(err)
	}
	remaining := func() string {
		var out string
		if err := db.QueryRowContext(ctx, `
			SELECT group_concat(external_id) FROM (SELECT external_id FROM items WHERE source = ? ORDER BY external_id)`,
			config.SourceKubernetes).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	ingress := []config.DiscoveredItem{item("media/photos:0")}
	if _, err := UpsertDiscovered(ctx, db, config.SourceKubernetes, ingress, "httproute:"); err != nil {
		t.Fatal(err)
	}
	if got := remaining(); got != "httproute:media/films:0,media/photos:0" {
		t.Fatalf("partial sync left %s", got)
	}
	if _, err := UpsertDiscovered(ctx, db, config.SourceKubernetes, ingress); err != nil {
		t.Fatal(err)
	}
	if got := remaining(); got != "media/photos:0" {
		t.Fatalf("complete sync left %s", got)
	}
}
