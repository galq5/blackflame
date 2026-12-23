package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

var (
	ErrInvalidPassword        = errors.New("invalid password")
	ErrRateLimited            = errors.New("too many attempts; try again later")
	ErrAlreadyConfigured      = errors.New("password is already configured")
	ErrNotAuthenticated       = errors.New("not authenticated")
	ErrPasswordManagedByEnv   = errors.New("password is managed by the environment")
	ErrPasswordNotConfigured  = errors.New("password is not configured")
	ErrConcurrentPasswordEdit = errors.New("password changed concurrently; try again")
)

const (
	passwordSetting = "auth.password_hash"
	// envCredentialSetting holds an Argon2id hash of the environment password.
	// It only identifies the credential that sessions were created with; logins
	// are always checked against the environment value itself.
	envCredentialSetting = "auth.env_credential_hash"
	sessionTTL           = 7 * 24 * time.Hour
)

type Session struct {
	ID        string    `json:"-"`
	CSRF      string    `json:"csrf"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type Manager struct {
	db          *sql.DB
	envPassword string
	// envFingerprint identifies the environment password in session rows. It
	// is derived from a salted Argon2id hash, never from the password itself,
	// so a leaked database or backup does not allow fast offline guessing.
	envFingerprint string
	limiter        *limiter
}

func New(ctx context.Context, db *sql.DB, envPassword string) (*Manager, error) {
	manager := &Manager{
		db:          db,
		envPassword: envPassword,
		limiter:     newLimiter(10, 5*time.Minute),
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return nil, fmt.Errorf("cleanup sessions: %w", err)
	}
	if err := manager.initEnvCredential(ctx); err != nil {
		return nil, err
	}
	return manager, nil
}

// initEnvCredential loads or creates the hash that identifies the environment
// password. Reusing the hash while the password is unchanged keeps sessions
// valid across restarts; a different password gets a new hash, which
// invalidates every session created with the previous one.
func (m *Manager) initEnvCredential(ctx context.Context) error {
	if m.envPassword == "" {
		if _, err := m.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, envCredentialSetting); err != nil {
			return fmt.Errorf("clear environment credential: %w", err)
		}
		return nil
	}
	var hash string
	err := m.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, envCredentialSetting).Scan(&hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read environment credential: %w", err)
	}
	if hash != "" {
		// A malformed hash is replaced below like a changed password.
		if ok, err := VerifyPassword(m.envPassword, hash); err == nil && ok {
			m.envFingerprint = credentialFingerprint("env", hash)
			return nil
		}
	}
	hash, err = HashPassword(m.envPassword)
	if err != nil {
		return err
	}
	if _, err := m.db.ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, envCredentialSetting, hash); err != nil {
		return fmt.Errorf("store environment credential: %w", err)
	}
	m.envFingerprint = credentialFingerprint("env", hash)
	return nil
}

func (m *Manager) PasswordConfigured(ctx context.Context) (bool, error) {
	if m.envPassword != "" {
		return true, nil
	}
	var value string
	err := m.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, passwordSetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read password setting: %w", err)
	}
	return value != "", nil
}

func (m *Manager) SetPassword(ctx context.Context, password string) error {
	if len(password) < 8 {
		return fmt.Errorf("password must be at least 8 characters")
	}
	configured, err := m.PasswordConfigured(ctx)
	if err != nil {
		return err
	}
	if configured {
		return ErrAlreadyConfigured
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin password setup: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value WHERE settings.value = ''`, passwordSetting, hash)
	if err != nil {
		return fmt.Errorf("store password: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check password setup result: %w", err)
	}
	if affected == 0 {
		return ErrAlreadyConfigured
	}
	// A new password invalidates every session issued before it existed.
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("invalidate sessions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store password: %w", err)
	}
	return nil
}

// ChangePassword rotates the stored password after verifying the current one.
// All existing sessions, including the caller's, are invalidated so a leaked
// password or session cannot outlive the rotation.
func (m *Manager) ChangePassword(ctx context.Context, currentPassword, newPassword string) error {
	if m.envPassword != "" {
		return ErrPasswordManagedByEnv
	}
	if len(newPassword) < 8 {
		return fmt.Errorf("password must be at least 8 characters")
	}
	var hash string
	err := m.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, passwordSetting).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && hash == "") {
		return ErrPasswordNotConfigured
	}
	if err != nil {
		return fmt.Errorf("read password hash: %w", err)
	}
	ok, err := VerifyPassword(currentPassword, hash)
	if err != nil {
		return err
	}
	if !ok {
		return ErrInvalidPassword
	}
	newHash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin password change: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE settings SET value = ? WHERE key = ? AND value = ?`, newHash, passwordSetting, hash)
	if err != nil {
		return fmt.Errorf("store password: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check password change result: %w", err)
	}
	if affected == 0 {
		return ErrConcurrentPasswordEdit
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("invalidate sessions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store password: %w", err)
	}
	return nil
}

// LogoutAll deletes every session, signing out all browsers for this instance.
func (m *Manager) LogoutAll(ctx context.Context) error {
	if _, err := m.db.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("logout all sessions: %w", err)
	}
	return nil
}

func (m *Manager) Login(ctx context.Context, password, clientIP string) (*Session, error) {
	if !m.limiter.Allow(clientIP) {
		return nil, ErrRateLimited
	}
	ok, credentialFP, err := m.verify(ctx, password)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrInvalidPassword
	}
	m.limiter.Success(clientIP)

	// Opportunistically prune expired sessions so a long-running process does
	// not accumulate rows between restarts.
	_, _ = m.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, time.Now().UTC().Format(time.RFC3339))

	id, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	csrf, err := randomToken(24)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	session := &Session{
		ID:        id,
		CSRF:      csrf,
		Role:      "admin",
		CreatedAt: now,
		ExpiresAt: now.Add(sessionTTL),
	}
	_, err = m.db.ExecContext(ctx, `
		INSERT INTO sessions(id, csrf, role, created_at, expires_at, credential_fp)
		VALUES (?, ?, ?, ?, ?, ?)`,
		session.ID, session.CSRF, session.Role,
		session.CreatedAt.Format(time.RFC3339), session.ExpiresAt.Format(time.RFC3339),
		credentialFP,
	)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	return session, nil
}

func (m *Manager) Authenticate(ctx context.Context, token string) (*Session, error) {
	if token == "" {
		return nil, ErrNotAuthenticated
	}
	var session Session
	var created, expires, credentialFP string
	err := m.db.QueryRowContext(ctx, `
		SELECT id, csrf, role, created_at, expires_at, credential_fp
		FROM sessions WHERE id = ?`, token).Scan(&session.ID, &session.CSRF, &session.Role, &created, &expires, &credentialFP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotAuthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("load session: %w", err)
	}
	session.CreatedAt, _ = time.Parse(time.RFC3339, created)
	session.ExpiresAt, _ = time.Parse(time.RFC3339, expires)
	if time.Now().UTC().After(session.ExpiresAt) {
		_ = m.Logout(ctx, token)
		return nil, ErrNotAuthenticated
	}
	// Sessions are bound to the credential that created them. This also
	// rejects legacy rows created before credential fingerprints existed.
	currentFP, err := m.currentCredentialFingerprint(ctx)
	if err != nil {
		return nil, err
	}
	if credentialFP == "" || subtle.ConstantTimeCompare([]byte(credentialFP), []byte(currentFP)) != 1 {
		_ = m.Logout(ctx, token)
		return nil, ErrNotAuthenticated
	}
	return &session, nil
}

func (m *Manager) Logout(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	_, err := m.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, token)
	return err
}

func (m *Manager) verify(ctx context.Context, password string) (bool, string, error) {
	if m.envPassword != "" {
		ok := subtle.ConstantTimeCompare([]byte(password), []byte(m.envPassword)) == 1
		return ok, m.envFingerprint, nil
	}
	var hash string
	err := m.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, passwordSetting).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && hash == "") {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("read password hash: %w", err)
	}
	ok, err := VerifyPassword(password, hash)
	if err != nil {
		return false, "", err
	}
	return ok, credentialFingerprint("stored", hash), nil
}

func (m *Manager) currentCredentialFingerprint(ctx context.Context) (string, error) {
	if m.envPassword != "" {
		return m.envFingerprint, nil
	}
	var hash string
	err := m.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, passwordSetting).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && hash == "") {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read password hash: %w", err)
	}
	return credentialFingerprint("stored", hash), nil
}

// credentialFingerprint derives a one-way marker for the active credential from
// its Argon2id hash. Never pass a plaintext password: SHA-256 is far too fast
// to protect one. The source prefix keeps environment and stored credentials distinct even if
// their values happen to be identical.
func credentialFingerprint(kind, passwordHash string) string {
	sum := sha256.Sum256([]byte("blackflame-auth-" + kind + "\x00" + passwordHash))
	return kind + ":" + hex.EncodeToString(sum[:])
}

func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	const (
		memory      = 32 * 1024
		iterations  = 3
		parallelism = 2
		keyLength   = 32
	)
	hash := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, keyLength)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		memory, iterations, parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

func VerifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, fmt.Errorf("unsupported password hash")
	}
	var memory, iterations, parallelism int
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &parallelism); err != nil {
		return false, fmt.Errorf("parse password hash: %w", err)
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("decode salt: %w", err)
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("decode hash: %w", err)
	}
	if len(salt) == 0 || len(expected) == 0 {
		return false, fmt.Errorf("password hash has empty salt or digest")
	}
	if len(salt) > 1024 || len(expected) > 1024 {
		return false, fmt.Errorf("password hash salt or digest is too large")
	}
	if memory < 8 || iterations < 1 || parallelism < 1 || parallelism > 255 {
		return false, fmt.Errorf("password hash has invalid parameters")
	}
	if memory > 1<<20 || iterations > 64 || parallelism > 64 {
		return false, fmt.Errorf("password hash parameters are too large")
	}
	actual := argon2.IDKey([]byte(password), salt, uint32(iterations), uint32(memory), uint8(parallelism), uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

func randomToken(bytes int) (string, error) {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

type limiter struct {
	mu       sync.Mutex
	max      int
	window   time.Duration
	attempts map[string]*attempt
}

type attempt struct {
	count int
	reset time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, attempts: map[string]*attempt{}}
}

// maxTrackedAttempts bounds the limiter map so attacker-supplied keys cannot
// grow it (and the sweep cost) without limit. When full, the oldest entry is
// evicted rather than failing closed for every new client.
const maxTrackedAttempts = 8192

func (l *limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for attemptKey, entry := range l.attempts {
		if now.After(entry.reset) {
			delete(l.attempts, attemptKey)
		}
	}
	entry, ok := l.attempts[key]
	if !ok || now.After(entry.reset) {
		if len(l.attempts) >= maxTrackedAttempts {
			// Evict the entry with the earliest reset rather than failing
			// closed for every new client once the table is full. Failing
			// closed here lets an attacker with many source addresses lock
			// legitimate users out of the login endpoint.
			var oldestKey string
			var oldest time.Time
			for attemptKey, candidate := range l.attempts {
				if oldestKey == "" || candidate.reset.Before(oldest) {
					oldestKey, oldest = attemptKey, candidate.reset
				}
			}
			if oldestKey != "" {
				delete(l.attempts, oldestKey)
			}
		}
		l.attempts[key] = &attempt{count: 1, reset: now.Add(l.window)}
		return true
	}
	if entry.count >= l.max {
		return false
	}
	entry.count++
	return true
}

func (l *limiter) Success(key string) {
	l.mu.Lock()
	delete(l.attempts, key)
	l.mu.Unlock()
}

// AllowAttempt exposes the same per-client limiter used for login so
// first-run setup cannot be used to run Argon2 unboundedly.
func (m *Manager) AllowAttempt(clientIP string) bool {
	return m.limiter.Allow(clientIP)
}

// ClearAttempts resets the limiter for a client after a successful setup.
func (m *Manager) ClearAttempts(clientIP string) {
	m.limiter.Success(clientIP)
}

func SessionTTL() time.Duration { return sessionTTL }
