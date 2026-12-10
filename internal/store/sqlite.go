package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	"github.com/galq/blackflame/internal/config"
)

//go:embed migrations/*.sql
var migrations embed.FS

func OpenSQLite(path string) (*sql.DB, error) {
	if path == "" {
		return nil, fmt.Errorf("database path is required")
	}

	// Apply pragmas through the DSN so every pooled connection gets them.
	// foreign_keys is per-connection in SQLite; setting it once on the pool is
	// not enough.
	const pragmas = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	dsn := path
	if path == ":memory:" {
		dsn = "file:blackflame?mode=memory&cache=shared&" + pragmas
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		dsn = "file:" + path + separator + pragmas + "&_pragma=journal_mode(WAL)"
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if path == ":memory:" {
		// Shared-cache in-memory SQLite takes table-level locks, and
		// SQLITE_LOCKED conflicts are not retried by busy_timeout. With a
		// connection pool those conflicts surface as spurious "database
		// table is locked" errors, so pin the whole DB to one connection.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
	}
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if path != ":memory:" {
		// The database contains password hashes, session tokens, and private
		// content; do not rely on the process umask for its permissions.
		if err := os.Chmod(path, 0o600); err != nil {
			db.Close()
			return nil, fmt.Errorf("secure database permissions: %w", err)
		}
	}
	return db, nil
}

func Migrate(ctx context.Context, db *sql.DB) error {
	goose.SetBaseFS(migrations)
	if err := goose.SetDialect("sqlite3"); err != nil {
		return fmt.Errorf("set goose dialect: %w", err)
	}
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return secureDatabaseFiles(ctx, db)
}

// secureDatabaseFiles tightens the main database and SQLite WAL/SHM sidecar
// permissions. Sidecars are created lazily by SQLite, so this must run after
// migrations have performed the first write.
func secureDatabaseFiles(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return fmt.Errorf("inspect database files: %w", err)
	}
	defer rows.Close()
	var mainPath string
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return fmt.Errorf("inspect database files: %w", err)
		}
		if name == "main" {
			mainPath = file
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect database files: %w", err)
	}
	if mainPath == "" {
		return nil
	}
	for _, path := range []string{mainPath, mainPath + "-wal", mainPath + "-shm"} {
		if err := os.Chmod(path, 0o600); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("secure database file %s: %w", path, err)
		}
	}
	return nil
}

func EnsureDefaults(ctx context.Context, db *sql.DB) error {
	defaults := config.Default()

	settings := map[string]any{
		"branding":  defaults.Branding,
		"theme":     defaults.Theme,
		"layout":    defaults.Layout,
		"widgets":   defaults.Widgets,
		"search":    defaults.Search,
		"weather":   defaults.Weather,
		"status":    defaults.Status,
		"discovery": defaults.Discovery,
		"icons":     defaults.Icons,
	}
	for key, value := range settings {
		raw, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("marshal default %s: %w", key, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO settings(key, value) VALUES (?, ?)`, key, string(raw)); err != nil {
			return fmt.Errorf("seed default %s: %w", key, err)
		}
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM boards`).Scan(&count); err != nil {
		return fmt.Errorf("count boards: %w", err)
	}
	if count > 0 {
		return nil
	}

	// Seed the home board and its sections in one transaction so a crash
	// between the inserts cannot leave a permanently section-less board
	// (the count check above would skip re-seeding on every later start).
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin defaults: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO boards(slug, name, is_public, sort_order) VALUES ('home', 'Home', 1, 0)`)
	if err != nil {
		return fmt.Errorf("seed default board: %w", err)
	}
	boardID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("default board id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sections(board_id, name, is_public, sort_order) VALUES (?, 'Apps', 1, 0), (?, 'Bookmarks', 1, 1)`, boardID, boardID); err != nil {
		return fmt.Errorf("seed default sections: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit defaults: %w", err)
	}
	return nil
}
