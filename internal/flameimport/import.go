package flameimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	_ "modernc.org/sqlite"
)

type Result struct {
	Apps       int `json:"apps"`
	Categories int `json:"categories"`
	Bookmarks  int `json:"bookmarks"`
	Skipped    int `json:"skipped"`
}

type flameApp struct {
	Name        string
	URL         string
	Icon        string
	Pinned      bool
	Order       int
	Public      bool
	Description string
	CategoryID  int64
}

type flameCategory struct {
	ID     int64
	Name   string
	Pinned bool
	Order  int
	Public bool
}

type flameBookmark struct {
	Name       string
	URL        string
	CategoryID int64
	Icon       string
	Public     bool
	Order      int
}

func Import(ctx context.Context, target *sql.DB, flamePath string, replace bool) (Result, error) {
	// Escape the characters that would otherwise terminate the path portion
	// of the DSN, and wait briefly on locks so importing from a running
	// Flame instance does not fail instantly.
	escapedPath := strings.ReplaceAll(flamePath, "?", "%3F")
	escapedPath = strings.ReplaceAll(escapedPath, "#", "%23")
	source, err := sql.Open("sqlite", "file:"+escapedPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return Result{}, fmt.Errorf("open Flame database: %w", err)
	}
	defer source.Close()
	if err := source.PingContext(ctx); err != nil {
		return Result{}, fmt.Errorf("open Flame database: %w", err)
	}
	if err := requireTable(ctx, source, "apps"); err != nil {
		return Result{}, err
	}
	if err := requireTable(ctx, source, "categories"); err != nil {
		return Result{}, err
	}
	if err := requireTable(ctx, source, "bookmarks"); err != nil {
		return Result{}, err
	}

	apps, err := readApps(ctx, source)
	if err != nil {
		return Result{}, err
	}
	categories, err := readCategories(ctx, source)
	if err != nil {
		return Result{}, err
	}
	bookmarks, err := readBookmarks(ctx, source)
	if err != nil {
		return Result{}, err
	}

	tx, err := target.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, fmt.Errorf("begin import: %w", err)
	}
	defer tx.Rollback()

	if replace {
		if _, err := tx.ExecContext(ctx, `DELETE FROM boards`); err != nil {
			return Result{}, fmt.Errorf("clear existing content: %w", err)
		}
	}
	boardID, err := ensureHomeBoard(ctx, tx)
	if err != nil {
		return Result{}, err
	}
	appsSection, err := ensureSection(ctx, tx, boardID, "Apps")
	if err != nil {
		return Result{}, err
	}
	bookmarksSection, err := ensureSection(ctx, tx, boardID, "Bookmarks")
	if err != nil {
		return Result{}, err
	}

	result := Result{}
	sectionByCategory := map[int64]int64{}
	for _, category := range categories {
		if category.Name == "" {
			result.Skipped++
			continue
		}
		sectionID, err := ensureCategorySection(ctx, tx, boardID, category.Name, category.Public, category.Pinned, category.Order)
		if err != nil {
			return Result{}, err
		}
		sectionByCategory[category.ID] = sectionID
		result.Categories++
	}

	for index, app := range apps {
		if app.Name == "" {
			result.Skipped++
			continue
		}
		normalizedURL, ok := normalizeURL(app.URL)
		if !ok {
			result.Skipped++
			continue
		}
		sectionID := appsSection
		if mapped, ok := sectionByCategory[app.CategoryID]; ok {
			sectionID = mapped
		}
		exists, err := itemExists(ctx, tx, sectionID, "app", app.Name, normalizedURL)
		if err != nil {
			return Result{}, err
		}
		if exists {
			result.Skipped++
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO items(
				board_id, section_id, kind, name, url, icon, description,
				is_public, is_pinned, source, sort_order
			) VALUES (?, ?, 'app', ?, ?, ?, ?, ?, ?, 'manual', ?)`,
			boardID, sectionID, app.Name, normalizedURL, app.Icon, app.Description,
			boolInt(app.Public), boolInt(app.Pinned), orderValue(app.Order, index),
		); err != nil {
			return Result{}, fmt.Errorf("import app %q: %w", app.Name, err)
		}
		result.Apps++
	}

	for index, bookmark := range bookmarks {
		if bookmark.Name == "" {
			result.Skipped++
			continue
		}
		normalizedURL, ok := normalizeURL(bookmark.URL)
		if !ok {
			result.Skipped++
			continue
		}
		sectionID := bookmarksSection
		if mapped, ok := sectionByCategory[bookmark.CategoryID]; ok {
			sectionID = mapped
		}
		exists, err := itemExists(ctx, tx, sectionID, "bookmark", bookmark.Name, normalizedURL)
		if err != nil {
			return Result{}, err
		}
		if exists {
			result.Skipped++
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO items(
				board_id, section_id, kind, name, url, icon,
				is_public, source, sort_order
			) VALUES (?, ?, 'bookmark', ?, ?, ?, ?, 'manual', ?)`,
			boardID, sectionID, bookmark.Name, normalizedURL, bookmark.Icon,
			boolInt(bookmark.Public), orderValue(bookmark.Order, index),
		); err != nil {
			return Result{}, fmt.Errorf("import bookmark %q: %w", bookmark.Name, err)
		}
		result.Bookmarks++
	}

	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit import: %w", err)
	}
	return result, nil
}

func readApps(ctx context.Context, db *sql.DB) ([]flameApp, error) {
	categoryExpr := "0"
	hasCategory, err := tableHasColumn(ctx, db, "apps", "categoryId")
	if err != nil {
		return nil, err
	}
	if hasCategory {
		categoryExpr = "COALESCE(categoryId, 0)"
	}
	query := fmt.Sprintf(`
		SELECT COALESCE(name, ''), COALESCE(url, ''), COALESCE(icon, ''), COALESCE(isPinned, 0),
		       COALESCE(orderId, 0), COALESCE(isPublic, 1), COALESCE(description, ''), %s
		FROM apps`, categoryExpr)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("read Flame apps: %w", err)
	}
	defer rows.Close()
	var apps []flameApp
	for rows.Next() {
		var app flameApp
		var pinned, public int
		if err := rows.Scan(&app.Name, &app.URL, &app.Icon, &pinned, &app.Order, &public, &app.Description, &app.CategoryID); err != nil {
			return nil, fmt.Errorf("scan Flame app: %w", err)
		}
		app.Pinned = pinned == 1
		app.Public = public == 1
		// A single NULL row must not abort the whole import; a padded URL
		// would silently disable status checks later.
		app.Name = strings.TrimSpace(app.Name)
		app.URL = strings.TrimSpace(app.URL)
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

func tableHasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("inspect Flame table %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name       string
			columnType string
			notNull    int
			defaultVal sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultVal, &primaryKey); err != nil {
			return false, fmt.Errorf("inspect Flame table %s: %w", table, err)
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("inspect Flame table %s: %w", table, err)
	}
	return false, nil
}

func readCategories(ctx context.Context, db *sql.DB) ([]flameCategory, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, COALESCE(name, ''), COALESCE(isPinned, 0), COALESCE(orderId, 0), COALESCE(isPublic, 1)
		FROM categories`)
	if err != nil {
		return nil, fmt.Errorf("read Flame categories: %w", err)
	}
	defer rows.Close()
	var categories []flameCategory
	for rows.Next() {
		var category flameCategory
		var pinned, public int
		if err := rows.Scan(&category.ID, &category.Name, &pinned, &category.Order, &public); err != nil {
			return nil, fmt.Errorf("scan Flame category: %w", err)
		}
		category.Name = strings.TrimSpace(category.Name)
		category.Pinned = pinned == 1
		category.Public = public == 1
		categories = append(categories, category)
	}
	return categories, rows.Err()
}

func readBookmarks(ctx context.Context, db *sql.DB) ([]flameBookmark, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(name, ''), COALESCE(url, ''), COALESCE(categoryId, 0),
		       COALESCE(icon, ''), COALESCE(isPublic, 1), COALESCE(orderId, 0)
		FROM bookmarks`)
	if err != nil {
		return nil, fmt.Errorf("read Flame bookmarks: %w", err)
	}
	defer rows.Close()
	var bookmarks []flameBookmark
	for rows.Next() {
		var bookmark flameBookmark
		var public int
		if err := rows.Scan(&bookmark.Name, &bookmark.URL, &bookmark.CategoryID, &bookmark.Icon, &public, &bookmark.Order); err != nil {
			return nil, fmt.Errorf("scan Flame bookmark: %w", err)
		}
		// A NULL categoryId falls back to the Bookmarks section via the
		// sectionByCategory lookup instead of failing the scan.
		bookmark.Name = strings.TrimSpace(bookmark.Name)
		bookmark.URL = strings.TrimSpace(bookmark.URL)
		bookmark.Public = public == 1
		bookmarks = append(bookmarks, bookmark)
	}
	return bookmarks, rows.Err()
}

func requireTable(ctx context.Context, db *sql.DB, name string) error {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("Flame database is missing table %q", name)
	}
	if err != nil {
		return fmt.Errorf("inspect Flame database: %w", err)
	}
	return nil
}

func ensureHomeBoard(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM boards WHERE slug = 'home'`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO boards(slug, name, is_public, sort_order) VALUES ('home', 'Home', 1, 0)`)
	if err != nil {
		return 0, fmt.Errorf("create home board: %w", err)
	}
	return result.LastInsertId()
}

func ensureSection(ctx context.Context, tx *sql.Tx, boardID int64, name string) (int64, error) {
	return ensureSectionWithVisibility(ctx, tx, boardID, name, true, false, 0)
}

// ensureCategorySection applies Flame category metadata even when a section
// with the same name already exists (for example the default Apps/Bookmarks
// sections created before the import).
func ensureCategorySection(ctx context.Context, tx *sql.Tx, boardID int64, name string, public, pinned bool, order int) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM sections WHERE board_id = ? AND name = ?`, boardID, name).Scan(&id)
	if err == nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sections SET is_public = ?, is_pinned = ?, sort_order = ?
			WHERE id = ?`, boolInt(public), boolInt(pinned), order, id); err != nil {
			return 0, fmt.Errorf("update category section %q: %w", name, err)
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO sections(board_id, name, is_public, is_pinned, sort_order)
		VALUES (?, ?, ?, ?, ?)`, boardID, name, boolInt(public), boolInt(pinned), order)
	if err != nil {
		return 0, fmt.Errorf("create section %q: %w", name, err)
	}
	return result.LastInsertId()
}

func ensureSectionWithVisibility(ctx context.Context, tx *sql.Tx, boardID int64, name string, public, pinned bool, order int) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM sections WHERE board_id = ? AND name = ?`, boardID, name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO sections(board_id, name, is_public, is_pinned, sort_order)
		VALUES (?, ?, ?, ?, ?)`, boardID, name, boolInt(public), boolInt(pinned), order)
	if err != nil {
		return 0, fmt.Errorf("create section %q: %w", name, err)
	}
	return result.LastInsertId()
}

func itemExists(ctx context.Context, tx *sql.Tx, sectionID int64, kind, name, url string) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM items
		WHERE section_id = ? AND kind = ? AND name = ? AND url = ?
		LIMIT 1`, sectionID, kind, name, url).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check existing item: %w", err)
	}
	return true, nil
}

// normalizeURL trims whitespace, treats scheme-less addresses (including
// host:port forms) as http:// URLs, and only accepts http/https URLs.
func normalizeURL(value string) (string, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", false
	}
	if !hasExplicitScheme(trimmed) {
		trimmed = "http://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	return trimmed, true
}

func hasExplicitScheme(value string) bool {
	if strings.Contains(value, "://") {
		return true
	}
	colon := strings.IndexAny(value, ":/?#")
	if colon <= 0 || value[colon] != ':' {
		return false
	}
	candidate := value[:colon]
	if !isSchemeStart(candidate[0]) {
		return false
	}
	for i := 1; i < len(candidate); i++ {
		if !isSchemeChar(candidate[i]) {
			return false
		}
	}
	// A colon followed by digits is a host:port (for example
	// jellyfin.lan:8096), not a URL scheme.
	remainder := value[colon+1:]
	return remainder == "" || remainder[0] < '0' || remainder[0] > '9'
}

func isSchemeStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isSchemeChar(c byte) bool {
	return isSchemeStart(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
}

func validURL(value string) bool {
	_, ok := normalizeURL(value)
	return ok
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func orderValue(order, fallback int) int {
	if order > 0 {
		return order
	}
	return fallback
}
