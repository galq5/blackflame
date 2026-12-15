package flameimport

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/galq/blackflame/internal/config"
	"github.com/galq/blackflame/internal/store"
)

func TestImportFlameDatabase(t *testing.T) {
	flamePath := filepath.Join(t.TempDir(), "flame.sqlite")
	flame, err := sql.Open("sqlite", flamePath)
	if err != nil {
		t.Fatal(err)
	}
	defer flame.Close()
	statements := []string{
		`CREATE TABLE apps (name TEXT, url TEXT, icon TEXT, isPinned INTEGER, orderId INTEGER, isPublic INTEGER, description TEXT)`,
		`CREATE TABLE categories (id INTEGER PRIMARY KEY, name TEXT, isPinned INTEGER, orderId INTEGER, isPublic INTEGER)`,
		`CREATE TABLE bookmarks (name TEXT, url TEXT, categoryId INTEGER, icon TEXT, isPublic INTEGER, orderId INTEGER)`,
		`INSERT INTO categories(id, name, isPinned, orderId, isPublic) VALUES (1, 'Media', 0, 0, 1)`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('Immich', 'https://photos.example.com', 'immich', 1, 0, 1, 'Photos')`,
		`INSERT INTO bookmarks(name, url, categoryId, icon, isPublic, orderId) VALUES ('Wiki', 'https://wiki.example.com', 1, 'bookstack', 0, 0)`,
	}
	for _, statement := range statements {
		if _, err := flame.Exec(statement); err != nil {
			t.Fatalf("seed Flame database: %v", err)
		}
	}

	target, err := store.OpenSQLite(filepath.Join(t.TempDir(), "blackflame.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	ctx := context.Background()
	if err := store.Migrate(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDefaults(ctx, target); err != nil {
		t.Fatal(err)
	}
	result, err := Import(ctx, target, flamePath, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Apps != 1 || result.Categories != 1 || result.Bookmarks != 1 || result.Skipped != 0 {
		t.Fatalf("unexpected import result: %+v", result)
	}
	cfg, err := store.LoadConfig(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	boards, sections, items := cfg.Counts()
	if boards != 1 || sections < 3 || items != 2 {
		t.Fatalf("unexpected counts: %d %d %d", boards, sections, items)
	}
	var foundApp, foundBookmark bool
	for _, board := range cfg.Boards {
		for _, section := range board.Sections {
			for _, item := range section.Items {
				switch item.Name {
				case "Immich":
					foundApp = item.Pinned && item.IsPublic() && item.Description == "Photos"
				case "Wiki":
					foundBookmark = !item.IsPublic() && section.Name == "Media"
				}
			}
		}
	}
	if !foundApp || !foundBookmark {
		t.Fatalf("imported content missing: app=%v bookmark=%v", foundApp, foundBookmark)
	}
	second, err := Import(ctx, target, flamePath, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.Apps != 0 || second.Bookmarks != 0 || second.Skipped != 2 {
		t.Fatalf("merge import was not idempotent: %+v", second)
	}
	cfg, err = store.LoadConfig(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, count := cfg.Counts(); count != 2 {
		t.Fatalf("duplicate items after merge import: %d", count)
	}
}

func TestNormalizeURL(t *testing.T) {
	tests := []struct {
		input string
		want  string
		ok    bool
	}{
		{input: "example.com", want: "http://example.com", ok: true},
		{input: "  jellyfin.lan:8096  ", want: "http://jellyfin.lan:8096", ok: true},
		{input: "jellyfin.lan:8096/web/index.html", want: "http://jellyfin.lan:8096/web/index.html", ok: true},
		{input: "http://example.com", want: "http://example.com", ok: true},
		{input: " https://example.com/path?q=1 ", want: "https://example.com/path?q=1", ok: true},
		{input: "HTTPS://Example.com", want: "HTTPS://Example.com", ok: true},
		{input: "javascript:alert(1)", ok: false},
		{input: "data:text/html,<h1>hi</h1>", ok: false},
		{input: "ftp://example.com/file", ok: false},
		{input: "file:///etc/passwd", ok: false},
		{input: "", ok: false},
		{input: "   ", ok: false},
		{input: "http://", ok: false},
	}
	for _, test := range tests {
		got, ok := normalizeURL(test.input)
		if got != test.want || ok != test.ok {
			t.Errorf("normalizeURL(%q) = (%q, %v), want (%q, %v)", test.input, got, ok, test.want, test.ok)
		}
		if ok != validURL(test.input) {
			t.Errorf("validURL(%q) = %v, want %v", test.input, !ok, ok)
		}
	}
}

func TestImportNormalizesURLsAndRejectsDangerousSchemes(t *testing.T) {
	flamePath := filepath.Join(t.TempDir(), "flame-urls.sqlite")
	flame, err := sql.Open("sqlite", flamePath)
	if err != nil {
		t.Fatal(err)
	}
	defer flame.Close()
	statements := []string{
		`CREATE TABLE apps (name TEXT, url TEXT, icon TEXT, isPinned INTEGER, orderId INTEGER, isPublic INTEGER, description TEXT)`,
		`CREATE TABLE categories (id INTEGER PRIMARY KEY, name TEXT, isPinned INTEGER, orderId INTEGER, isPublic INTEGER)`,
		`CREATE TABLE bookmarks (name TEXT, url TEXT, categoryId INTEGER, icon TEXT, isPublic INTEGER, orderId INTEGER)`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('Jellyfin', ' jellyfin.lan:8096 ', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('PlainHTTP', 'http://plain.example.com', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('Secure', 'https://secure.example.com', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('Dup', 'dup.example.com', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('Dup', ' http://dup.example.com ', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('JS', 'javascript:alert(1)', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('Data', 'data:text/html,hi', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('FTP', 'ftp://example.com/file', '', 0, 0, 1, '')`,
		`INSERT INTO apps(name, url, icon, isPinned, orderId, isPublic, description) VALUES ('File', 'file:///etc/passwd', '', 0, 0, 1, '')`,
		`INSERT INTO bookmarks(name, url, categoryId, icon, isPublic, orderId) VALUES ('Wiki', 'wiki.lan:8080/wiki', 0, '', 1, 0)`,
		`INSERT INTO bookmarks(name, url, categoryId, icon, isPublic, orderId) VALUES ('Wiki', 'http://wiki.lan:8080/wiki', 0, '', 1, 0)`,
		`INSERT INTO bookmarks(name, url, categoryId, icon, isPublic, orderId) VALUES ('BadBookmark', 'javascript:alert(1)', 0, '', 1, 0)`,
	}
	for _, statement := range statements {
		if _, err := flame.Exec(statement); err != nil {
			t.Fatalf("seed Flame database: %v", err)
		}
	}

	target, err := store.OpenSQLite(filepath.Join(t.TempDir(), "blackflame.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	ctx := context.Background()
	if err := store.Migrate(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDefaults(ctx, target); err != nil {
		t.Fatal(err)
	}
	result, err := Import(ctx, target, flamePath, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Apps != 4 || result.Bookmarks != 1 || result.Skipped != 7 {
		t.Fatalf("unexpected import result: %+v", result)
	}
	cfg, err := store.LoadConfig(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	urls := map[string]string{}
	for _, board := range cfg.Boards {
		for _, section := range board.Sections {
			for _, item := range section.Items {
				urls[item.Name] = item.URL
			}
		}
	}
	wantURLs := map[string]string{
		"Jellyfin":  "http://jellyfin.lan:8096",
		"PlainHTTP": "http://plain.example.com",
		"Secure":    "https://secure.example.com",
		"Dup":       "http://dup.example.com",
		"Wiki":      "http://wiki.lan:8080/wiki",
	}
	if len(urls) != len(wantURLs) {
		t.Fatalf("imported items = %v, want %v", urls, wantURLs)
	}
	for name, want := range wantURLs {
		if got := urls[name]; got != want {
			t.Errorf("imported %s URL = %q, want %q", name, got, want)
		}
	}
}

func TestImportAppCategoryAndSectionMetadata(t *testing.T) {
	flamePath := filepath.Join(t.TempDir(), "flame-category.sqlite")
	flame, err := sql.Open("sqlite", flamePath)
	if err != nil {
		t.Fatal(err)
	}
	defer flame.Close()
	statements := []string{
		`CREATE TABLE apps (name TEXT, url TEXT, icon TEXT, categoryId INTEGER, isPinned INTEGER, orderId INTEGER, isPublic INTEGER, description TEXT)`,
		`CREATE TABLE categories (id INTEGER PRIMARY KEY, name TEXT, isPinned INTEGER, orderId INTEGER, isPublic INTEGER)`,
		`CREATE TABLE bookmarks (name TEXT, url TEXT, categoryId INTEGER, icon TEXT, isPublic INTEGER, orderId INTEGER)`,
		`INSERT INTO categories(id, name, isPinned, orderId, isPublic) VALUES (1, 'Apps', 1, 5, 0)`,
		`INSERT INTO apps(name, url, icon, categoryId, isPinned, orderId, isPublic, description) VALUES ('Immich', 'https://photos.example.com', 'immich', 1, 1, 0, 0, 'Photos')`,
		`INSERT INTO apps(name, url, icon, categoryId, isPinned, orderId, isPublic, description) VALUES ('', 'https://empty.example.com', '', 1, 0, 0, 1, '')`,
	}
	for _, statement := range statements {
		if _, err := flame.Exec(statement); err != nil {
			t.Fatalf("seed Flame database: %v", err)
		}
	}

	target, err := store.OpenSQLite(filepath.Join(t.TempDir(), "blackflame.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	ctx := context.Background()
	if err := store.Migrate(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDefaults(ctx, target); err != nil {
		t.Fatal(err)
	}
	result, err := Import(ctx, target, flamePath, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Apps != 1 || result.Skipped != 1 {
		t.Fatalf("unexpected import result: %+v", result)
	}
	cfg, err := store.LoadConfig(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	var appSection *config.Section
	var appItem *config.Item
	for bi := range cfg.Boards {
		for si := range cfg.Boards[bi].Sections {
			section := &cfg.Boards[bi].Sections[si]
			for ii := range section.Items {
				if section.Items[ii].Name == "Immich" {
					appSection = section
					appItem = &section.Items[ii]
				}
			}
		}
	}
	if appSection == nil || appItem == nil {
		t.Fatal("imported app missing")
	}
	if appSection.Name != "Apps" || appSection.IsPublic() || !appSection.Pinned || appSection.SortOrder != 5 {
		t.Fatalf("category section metadata was not applied: %+v", appSection)
	}
	if appItem.IsPublic() || !appItem.Pinned {
		t.Fatalf("app metadata was not preserved: %+v", appItem)
	}
}

func TestConfigDefaults(t *testing.T) {
	if config.CurrentVersion != 1 {
		t.Fatal("unexpected config version")
	}
}
