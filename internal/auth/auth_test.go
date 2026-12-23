package auth

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/galq/blackflame/internal/store"
)

func testDB(t *testing.T) (*sql.DB, func()) {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDefaults(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db, func() { db.Close() }
}

func TestSetupLoginAndSession(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	configured, err := manager.PasswordConfigured(ctx)
	if err != nil || configured {
		t.Fatalf("expected unconfigured: %v %v", configured, err)
	}
	if err := manager.SetPassword(ctx, "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPassword(ctx, "another password"); err != ErrAlreadyConfigured {
		t.Fatalf("expected already configured, got %v", err)
	}
	var stored string
	if err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, passwordSetting).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "correct horse battery staple" || len(stored) < 20 {
		t.Fatalf("password was not hashed: %q", stored)
	}
	if _, err := manager.Login(ctx, "wrong password", "127.0.0.1"); err != ErrInvalidPassword {
		t.Fatalf("expected invalid password, got %v", err)
	}
	session, err := manager.Login(ctx, "correct horse battery staple", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if session.CSRF == "" || session.Role != "admin" {
		t.Fatalf("unexpected session: %+v", session)
	}
	loaded, err := manager.Authenticate(ctx, session.ID)
	if err != nil || loaded.ID != session.ID {
		t.Fatalf("authenticate: %v %+v", err, loaded)
	}
	if err := manager.Logout(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, session.ID); err != ErrNotAuthenticated {
		t.Fatalf("expected unauthenticated, got %v", err)
	}
}

func TestEnvironmentPassword(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "env-password")
	if err != nil {
		t.Fatal(err)
	}
	configured, err := manager.PasswordConfigured(ctx)
	if err != nil || !configured {
		t.Fatalf("expected configured: %v %v", configured, err)
	}
	if _, err := manager.Login(ctx, "env-password", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Login(ctx, "wrong", "127.0.0.1"); err != ErrInvalidPassword {
		t.Fatalf("expected invalid password, got %v", err)
	}
}

func TestConcurrentPasswordSetup(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}

	type attempt struct {
		password string
		err      error
	}
	start := make(chan struct{})
	results := make(chan attempt, 2)
	for _, password := range []string{"first password", "second password"} {
		go func() {
			<-start
			results <- attempt{password, manager.SetPassword(ctx, password)}
		}()
	}
	close(start)

	var winner string
	for range 2 {
		result := <-results
		switch result.err {
		case nil:
			if winner != "" {
				t.Fatal("both setup attempts succeeded")
			}
			winner = result.password
		case ErrAlreadyConfigured:
		default:
			t.Fatalf("setup failed: %v", result.err)
		}
	}
	if winner == "" {
		t.Fatal("neither setup attempt succeeded")
	}
	if _, err := manager.Login(ctx, winner, "127.0.0.1"); err != nil {
		t.Fatalf("winning password did not authenticate: %v", err)
	}
}

func TestVerifyPasswordRejectsMalformedHashes(t *testing.T) {
	for _, hash := range []string{
		"",
		"$argon2id$v=19$m=32768,t=3,p=2$c2FsdA$",
		"$argon2id$v=19$m=0,t=3,p=2$c2FsdA$YWJj",
		"$argon2id$v=19$m=32768,t=0,p=2$c2FsdA$YWJj",
		"$argon2id$v=19$m=32768,t=3,p=0$c2FsdA$YWJj",
	} {
		if ok, err := VerifyPassword("anything", hash); err == nil || ok {
			t.Fatalf("malformed hash %q was not rejected: ok=%v err=%v", hash, ok, err)
		}
	}
}

func TestStoredPasswordChangeInvalidatesSessions(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPassword(ctx, "first password"); err != nil {
		t.Fatal(err)
	}
	oldSession, err := manager.Login(ctx, "first password", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, oldSession.ID); err != nil {
		t.Fatalf("session should work before password change: %v", err)
	}
	if err := manager.ChangePassword(ctx, "wrong password", "second password"); err != ErrInvalidPassword {
		t.Fatalf("expected invalid password for wrong current password, got %v", err)
	}
	if _, err := manager.Authenticate(ctx, oldSession.ID); err != nil {
		t.Fatalf("failed password change should keep session: %v", err)
	}
	if err := manager.ChangePassword(ctx, "first password", "second password"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, oldSession.ID); err != ErrNotAuthenticated {
		t.Fatalf("expected old session to be invalidated, got %v", err)
	}
	if _, err := manager.Login(ctx, "first password", "127.0.0.1"); err != ErrInvalidPassword {
		t.Fatalf("expected old password to fail, got %v", err)
	}
	newSession, err := manager.Login(ctx, "second password", "127.0.0.1")
	if err != nil {
		t.Fatalf("new password did not authenticate: %v", err)
	}
	if _, err := manager.Authenticate(ctx, newSession.ID); err != nil {
		t.Fatalf("new session did not authenticate: %v", err)
	}
}

func TestStoredPasswordChangeAcrossRestartInvalidatesSessions(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPassword(ctx, "first password"); err != nil {
		t.Fatal(err)
	}
	oldSession, err := manager.Login(ctx, "first password", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, oldSession.ID); err != nil {
		t.Fatalf("session should work before password change: %v", err)
	}
	// Simulate an out-of-band stored password rotation followed by a restart.
	newHash, err := HashPassword("second password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET value = ? WHERE key = ?`, newHash, passwordSetting); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Authenticate(ctx, oldSession.ID); err != ErrNotAuthenticated {
		t.Fatalf("expected old session to fail after stored rotation, got %v", err)
	}
	if _, err := restarted.Login(ctx, "first password", "127.0.0.1"); err != ErrInvalidPassword {
		t.Fatalf("expected old password to fail, got %v", err)
	}
	newSession, err := restarted.Login(ctx, "second password", "127.0.0.1")
	if err != nil {
		t.Fatalf("new password did not authenticate after restart: %v", err)
	}
	if _, err := restarted.Authenticate(ctx, newSession.ID); err != nil {
		t.Fatalf("new session did not authenticate: %v", err)
	}
}

func TestEnvironmentPasswordChangeInvalidatesSessions(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "old-env-password")
	if err != nil {
		t.Fatal(err)
	}
	oldSession, err := manager.Login(ctx, "old-env-password", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, oldSession.ID); err != nil {
		t.Fatalf("session should work before env password change: %v", err)
	}

	unchanged, err := New(ctx, db, "old-env-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unchanged.Authenticate(ctx, oldSession.ID); err != nil {
		t.Fatalf("session should survive restart with unchanged env password: %v", err)
	}

	rotated, err := New(ctx, db, "new-env-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.Authenticate(ctx, oldSession.ID); err != ErrNotAuthenticated {
		t.Fatalf("expected old session to fail after env password change, got %v", err)
	}
	if _, err := rotated.Login(ctx, "old-env-password", "127.0.0.1"); err != ErrInvalidPassword {
		t.Fatalf("expected old env password to fail, got %v", err)
	}
	newSession, err := rotated.Login(ctx, "new-env-password", "127.0.0.1")
	if err != nil {
		t.Fatalf("new env password did not authenticate: %v", err)
	}
	if _, err := rotated.Authenticate(ctx, newSession.ID); err != nil {
		t.Fatalf("new session did not authenticate: %v", err)
	}
	if err := rotated.ChangePassword(ctx, "new-env-password", "stored-password"); err != ErrPasswordManagedByEnv {
		t.Fatalf("expected env-managed password error, got %v", err)
	}
}

func TestSetPasswordAndLogoutAllInvalidateSessions(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO sessions(id, csrf, role, created_at, expires_at, credential_fp)
		VALUES ('pre-setup-session', 'csrf', 'admin', ?, ?, 'legacy-fingerprint')`,
		now, time.Now().UTC().Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPassword(ctx, "setup password"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, "pre-setup-session"); err != ErrNotAuthenticated {
		t.Fatalf("expected pre-setup session to be removed, got %v", err)
	}
	first, err := manager.Login(ctx, "setup password", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Login(ctx, "setup password", "127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.LogoutAll(ctx); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{first.ID, second.ID} {
		if _, err := manager.Authenticate(ctx, token); err != ErrNotAuthenticated {
			t.Fatalf("expected session %q to be signed out, got %v", token, err)
		}
	}
	if _, err := manager.Login(ctx, "setup password", "127.0.0.1"); err != nil {
		t.Fatalf("login after logout-all failed: %v", err)
	}
}

func TestLegacySessionWithoutCredentialFingerprintIsRejected(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	manager, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPassword(ctx, "setup password"); err != nil {
		t.Fatal(err)
	}
	session, err := manager.Login(ctx, "setup password", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE sessions SET credential_fp = '' WHERE id = ?`, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Authenticate(ctx, session.ID); err != ErrNotAuthenticated {
		t.Fatalf("expected legacy session to be rejected, got %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, session.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("legacy session was not pruned")
	}
}

func TestEnvironmentPasswordIsNotStoredAsFastHash(t *testing.T) {
	db, cleanup := testDB(t)
	defer cleanup()
	ctx := context.Background()
	const password = "env-password"
	manager, err := New(ctx, db, password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Login(ctx, password, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	var fingerprint, hash string
	if err := db.QueryRowContext(ctx, `SELECT credential_fp FROM sessions`).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	if fingerprint == "" || fingerprint == credentialFingerprint("env", password) {
		t.Fatalf("session stores a fast hash of the environment password: %q", fingerprint)
	}
	if err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, envCredentialSetting).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Fatalf("environment credential is not an Argon2id hash: %q", hash)
	}

	// Without an environment password its hash has no purpose anymore, and it
	// must never count as a configured password.
	unset, err := New(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if configured, err := unset.PasswordConfigured(ctx); err != nil || configured {
		t.Fatalf("removed environment password still counts as configured: %v %v", configured, err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings WHERE key = ?`, envCredentialSetting).Scan(&count); err != nil || count != 0 {
		t.Fatalf("environment credential hash was kept: count=%d err=%v", count, err)
	}
}
