package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/galq/blackflame/internal/store"
)

func TestExportAndBackupRequireExistingDatabase(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(dataDir, "blackflame.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDefaults(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	db.Close()

	exportPath := filepath.Join(t.TempDir(), "export.yaml")
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"export", "--data", dataDir, "--output", exportPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("export failed: %d %s", code, stderr.String())
	}
	info, err := os.Stat(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("export permissions are %o", info.Mode().Perm())
	}
	data, _ := os.ReadFile(exportPath)
	if !strings.Contains(string(data), "version: 1") {
		t.Fatalf("unexpected export: %s", data)
	}

	backupPath := filepath.Join(t.TempDir(), "backup.db")
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"backup", "--data", dataDir, "--output", backupPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup failed: %d %s", code, stderr.String())
	}
	info, err = os.Stat(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions are %o", info.Mode().Perm())
	}

	missing := filepath.Join(t.TempDir(), "missing")
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"export", "--data", missing}, &stdout, &stderr); code == 0 {
		t.Fatal("export unexpectedly succeeded for a missing database")
	}
	if _, err := os.Stat(filepath.Join(missing, "blackflame.db")); !os.IsNotExist(err) {
		t.Fatalf("export created a database in a missing data directory: %v", err)
	}
}

func TestReadPasswordRejectsBlankSources(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	for _, content := range []string{"", "\n", "  \t\r\n"} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BLACKFLAME_PASSWORD_FILE", file)
		t.Setenv("BLACKFLAME_PASSWORD", "")
		if password, err := readPassword(); err == nil {
			t.Fatalf("blank password file %q was accepted as %q", content, password)
		}
	}
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if password, err := readPassword(); err != nil || password != "from-file" {
		t.Fatalf("password file: %q %v", password, err)
	}

	t.Setenv("BLACKFLAME_PASSWORD_FILE", "")
	t.Setenv("BLACKFLAME_PASSWORD", "   ")
	if password, err := readPassword(); err == nil {
		t.Fatalf("blank BLACKFLAME_PASSWORD was accepted as %q", password)
	}
	// Compose passes an empty value when no password is set; that keeps the
	// documented first-run setup.
	t.Setenv("BLACKFLAME_PASSWORD", "")
	if password, err := readPassword(); err != nil || password != "" {
		t.Fatalf("unset password: %q %v", password, err)
	}
}
