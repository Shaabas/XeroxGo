package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	StaffRoleAdmin     = "ADMIN"
	StaffRoleAttendant = "ATTENDANT"

	MinStaffPasswordRunes = 12
	MaxStaffPasswordBytes = 72
	StaffSessionTTL       = 24 * time.Hour

	// Advisory lock key for serializing PostgreSQL operations that affect
	// the enabled-administrator invariant and staff credential state.
	pgStaffAdvisoryLockID int64 = 72839104
)

var (
	ErrStaffNotFound      = errors.New("staff user not found")
	ErrStaffExists        = errors.New("staff user already exists")
	ErrLastEnabledAdmin   = errors.New("cannot disable or demote the final enabled administrator")
	ErrInvalidPassword    = errors.New("invalid password")
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrInvalidRole        = errors.New("invalid staff role")
	ErrInvalidUsername    = errors.New("invalid username")
	ErrKioskNotFound      = errors.New("kiosk not found")
	ErrKioskExists        = errors.New("kiosk already exists")
	ErrInvalidKioskID     = errors.New("invalid kiosk id")
	ErrConcurrentUpdate   = errors.New("credentials changed concurrently; please retry")
)

var (
	bcryptCost         = 12
	validUsernameRegex = regexp.MustCompile(`^[a-zA-Z0-9._-]{2,64}$`)
	validKioskIDRegex  = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)
)

// StaffUser represents a staff account without sensitive credential hashes.
type StaffUser struct {
	Username       string   `json:"username"`
	Role           string   `json:"role"`
	Enabled        bool     `json:"enabled"`
	AssignedKiosks []string `json:"assigned_kiosks,omitempty"`
	CreatedAtNs    int64    `json:"created_at_ns"`
	UpdatedAtNs    int64    `json:"updated_at_ns"`
}

// Kiosk represents a registered kiosk in the operator registry.
type Kiosk struct {
	KioskID     string `json:"kiosk_id"`
	DisplayName string `json:"display_name"`
	Location    string `json:"location"`
	Enabled     bool   `json:"enabled"`
	CreatedAtNs int64  `json:"created_at_ns"`
	UpdatedAtNs int64  `json:"updated_at_ns"`
}

// hashPassword produces a standard bcrypt hash with cost bcryptCost.
func hashPassword(password string) (string, error) {
	bytes, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("bcrypt hash password: %w", err)
	}
	return string(bytes), nil
}

func computeIteratedHash(password, salt string, iterations int) string {
	h := sha256.New()
	h.Write([]byte(salt + ":" + password))
	digest := h.Sum(nil)
	for i := 1; i < iterations; i++ {
		h.Reset()
		h.Write(digest)
		digest = h.Sum(nil)
	}
	return hex.EncodeToString(digest)
}

func verifyPassword(password, storedHash string) bool {
	// Standard bcrypt hash verification ($2a$, $2b$, $2y$)
	if strings.HasPrefix(storedHash, "$2") {
		return bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(password)) == nil
	}

	// Legacy $sha256$ hash support for existing migrated admin records.
	// Retain until existing production administrator hash format is independently verified.
	parts := strings.Split(storedHash, "$")
	if len(parts) == 5 && parts[1] == "sha256" {
		var iterations int
		if _, err := fmt.Sscanf(parts[2], "%d", &iterations); err != nil || iterations < 1 {
			return false
		}
		salt := parts[3]
		expectedHash := parts[4]
		actualHash := computeIteratedHash(password, salt, iterations)
		return subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedHash)) == 1
	}

	return false
}

func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func validateStaffPassword(password string) error {
	if utf8.RuneCountInString(password) < MinStaffPasswordRunes {
		return fmt.Errorf("%w: must be at least %d characters", ErrInvalidPassword, MinStaffPasswordRunes)
	}
	if len([]byte(password)) > MaxStaffPasswordBytes {
		return fmt.Errorf("%w: must not exceed %d bytes", ErrInvalidPassword, MaxStaffPasswordBytes)
	}
	return nil
}

func validateUsername(username string) (string, error) {
	trimmed := strings.TrimSpace(username)
	if !validUsernameRegex.MatchString(trimmed) {
		return "", fmt.Errorf("%w: must be 2-64 characters (letters, digits, ., _, -)", ErrInvalidUsername)
	}
	return trimmed, nil
}

func validateRole(role string) (string, error) {
	r := strings.ToUpper(strings.TrimSpace(role))
	if r != StaffRoleAdmin && r != StaffRoleAttendant {
		return "", fmt.Errorf("%w: must be ADMIN or ATTENDANT", ErrInvalidRole)
	}
	return r, nil
}

func validateKioskID(kioskID string) (string, error) {
	trimmed := strings.TrimSpace(kioskID)
	if !validKioskIDRegex.MatchString(trimmed) {
		return "", fmt.Errorf("%w: must be 1-64 characters (letters, digits, ., _, -)", ErrInvalidKioskID)
	}
	return trimmed, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func monotonicNowNs(prevNs int64) int64 {
	nowNs := time.Now().UTC().UnixNano()
	if nowNs <= prevNs {
		return prevNs + 1
	}
	return nowNs
}

// beginSerializedStaffTx starts a transaction serialized across all staff-invariant mutations.
// On SQLite it acquires s.staffMu; on PostgreSQL it acquires a transaction-scoped advisory lock.
func (s *Store) beginSerializedStaffTx(ctx context.Context) (*sql.Tx, func(), error) {
	var unlock func()
	if s.dialect == "sqlite" {
		s.staffMu.Lock()
		unlock = func() { s.staffMu.Unlock() }
	} else {
		unlock = func() {}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		unlock()
		return nil, nil, err
	}

	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", pgStaffAdvisoryLockID); err != nil {
			_ = tx.Rollback()
			unlock()
			return nil, nil, fmt.Errorf("acquire staff advisory lock: %w", err)
		}
	}

	cleanup := func() {
		_ = tx.Rollback()
		unlock()
	}
	return tx, cleanup, nil
}

func (s *Store) staffRowLockSuffix() string {
	if s.dialect == "postgres" {
		return " FOR UPDATE"
	}
	return ""
}

// cutoverSQLiteStaffAuth performs a controlled one-time cutover for development SQLite databases.
// It rejects conflicting target rows, verifies an enabled ADMIN exists, revokes old sessions,
// and drops superseded tables only after preservation succeeds.
func cutoverSQLiteStaffAuth(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRow("SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name='admin_users'").Scan(&count); err != nil {
		return err
	}

	if count > 0 {
		var conflicts int
		if err := tx.QueryRow(`
			SELECT COUNT(1)
			FROM admin_users a
			JOIN staff_users s ON s.username = a.username
			WHERE s.password_hash != a.password_hash
			   OR s.role != 'ADMIN'
			   OR s.enabled != 1
		`).Scan(&conflicts); err != nil {
			return fmt.Errorf("check cutover conflicts: %w", err)
		}
		if conflicts > 0 {
			return fmt.Errorf("staff_auth cutover aborted: %d conflicting row(s) already exist in staff_users", conflicts)
		}

		if _, err := tx.Exec(`
			INSERT INTO staff_users (username, password_hash, role, enabled, created_at_ns, updated_at_ns)
			SELECT a.username, a.password_hash, 'ADMIN', 1, a.created_at_ns, a.updated_at_ns
			FROM admin_users a
			WHERE NOT EXISTS (SELECT 1 FROM staff_users s WHERE s.username = a.username)
		`); err != nil {
			return fmt.Errorf("copy admin_users: %w", err)
		}

		var enabledAdmins int
		if err := tx.QueryRow("SELECT COUNT(1) FROM staff_users WHERE role = 'ADMIN' AND enabled = 1").Scan(&enabledAdmins); err != nil {
			return fmt.Errorf("verify enabled admin: %w", err)
		}
		if enabledAdmins == 0 {
			return fmt.Errorf("staff_auth cutover aborted: no enabled ADMIN account exists after preservation")
		}
	}

	var hasOldSessions int
	if err := tx.QueryRow("SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name='admin_sessions'").Scan(&hasOldSessions); err != nil {
		return err
	}
	if hasOldSessions > 0 {
		if _, err := tx.Exec("DELETE FROM admin_sessions"); err != nil {
			return fmt.Errorf("revoke admin_sessions: %w", err)
		}
	}

	if _, err := tx.Exec("DROP TABLE IF EXISTS admin_sessions"); err != nil {
		return fmt.Errorf("drop admin_sessions: %w", err)
	}
	if _, err := tx.Exec("DROP TABLE IF EXISTS admin_users"); err != nil {
		return fmt.Errorf("drop admin_users: %w", err)
	}

	return tx.Commit()
}

// HasAnyAdmin returns true if at least one ADMIN user exists in staff_users.
func (s *Store) HasAnyAdmin(ctx context.Context) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("has admin: store is closed or nil")
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM staff_users WHERE role = 'ADMIN'").Scan(&count); err != nil {
		return false, fmt.Errorf("has admin: %w", err)
	}
	return count > 0, nil
}

// BootstrapStaffAdmin creates the initial ADMIN user if no ADMIN exists yet.
// Existing administrators are never overwritten, and username conflicts with
// non-administrator accounts fail closed.
func (s *Store) BootstrapStaffAdmin(ctx context.Context, username, initialPassword string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("bootstrap admin: store is closed or nil")
	}

	cleanUser, err := validateUsername(username)
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	if err := validateStaffPassword(initialPassword); err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}

	pwdHash, err := hashPassword(initialPassword)
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return fmt.Errorf("bootstrap admin: begin tx: %w", err)
	}
	defer cleanup()

	var adminCount int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(1) FROM staff_users WHERE role = 'ADMIN'").Scan(&adminCount); err != nil {
		return fmt.Errorf("bootstrap admin: count admins: %w", err)
	}
	if adminCount > 0 {
		return nil
	}

	var existingRole string
	err = tx.QueryRowContext(ctx, s.rebind("SELECT role FROM staff_users WHERE username = ?"+s.staffRowLockSuffix()), cleanUser).Scan(&existingRole)
	if err == nil {
		return fmt.Errorf("%w: username %q already exists with role %s", ErrStaffExists, cleanUser, existingRole)
	}
	if err != sql.ErrNoRows {
		return fmt.Errorf("bootstrap admin: check existing user: %w", err)
	}

	nowNs := time.Now().UTC().UnixNano()
	insQ := s.rebind(`
		INSERT INTO staff_users (username, password_hash, role, enabled, created_at_ns, updated_at_ns)
		VALUES (?, ?, ?, 1, ?, ?)
	`)
	if _, err := tx.ExecContext(ctx, insQ, cleanUser, pwdHash, StaffRoleAdmin, nowNs, nowNs); err != nil {
		return fmt.Errorf("bootstrap admin: insert: %w", err)
	}

	if s.dialect == "sqlite" {
		if err := tx.Commit(); err != nil {
			return err
		}
		return nil
	}
	return tx.Commit()
}

// LoginStaff atomically verifies staff credentials and issues a 24-hour session.
// Bcrypt verification runs outside the write transaction, and the exact credential
// version and enabled state are revalidated under a row lock before session insertion.
func (s *Store) LoginStaff(ctx context.Context, username, password string) (*StaffUser, string, time.Time, error) {
	if s == nil || s.db == nil {
		return nil, "", time.Time{}, fmt.Errorf("login staff: store is closed or nil")
	}

	cleanUser := strings.TrimSpace(username)
	if cleanUser == "" || password == "" {
		return nil, "", time.Time{}, ErrInvalidCredentials
	}

	var initialHash string
	var initialEnabled int
	var initialUpdatedAtNs int64
	readQ := s.rebind("SELECT password_hash, enabled, updated_at_ns FROM staff_users WHERE username = ?")
	err := s.db.QueryRowContext(ctx, readQ, cleanUser).Scan(&initialHash, &initialEnabled, &initialUpdatedAtNs)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, "", time.Time{}, ErrInvalidCredentials
		}
		return nil, "", time.Time{}, fmt.Errorf("login staff: query: %w", err)
	}

	if initialEnabled != 1 {
		return nil, "", time.Time{}, ErrInvalidCredentials
	}

	if !verifyPassword(password, initialHash) {
		return nil, "", time.Time{}, ErrInvalidCredentials
	}

	if s.beforeLoginLockFn != nil {
		s.beforeLoginLockFn()
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("login staff: begin tx: %w", err)
	}
	defer cleanup()

	var u StaffUser
	var lockedHash string
	var lockedEnabled int
	lockQ := s.rebind("SELECT username, password_hash, role, enabled, created_at_ns, updated_at_ns FROM staff_users WHERE username = ?" + s.staffRowLockSuffix())
	err = tx.QueryRowContext(ctx, lockQ, cleanUser).Scan(
		&u.Username, &lockedHash, &u.Role, &lockedEnabled, &u.CreatedAtNs, &u.UpdatedAtNs,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, "", time.Time{}, ErrInvalidCredentials
		}
		return nil, "", time.Time{}, fmt.Errorf("login staff: lock row: %w", err)
	}

	// Revalidate that account is still enabled and credentials did not change during bcrypt
	if lockedEnabled != 1 ||
		subtle.ConstantTimeCompare([]byte(lockedHash), []byte(initialHash)) != 1 ||
		u.UpdatedAtNs != initialUpdatedAtNs {
		return nil, "", time.Time{}, ErrInvalidCredentials
	}
	u.Enabled = true

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, "", time.Time{}, fmt.Errorf("login staff: rand: %w", err)
	}
	rawToken := hex.EncodeToString(tokenBytes)
	tokenH := hashToken(rawToken)

	now := time.Now().UTC()
	expiresAt := now.Add(StaffSessionTTL)

	insQ := s.rebind("INSERT INTO staff_sessions (token_hash, username, expires_at_ns, created_at_ns) VALUES (?, ?, ?, ?)")
	if _, err := tx.ExecContext(ctx, insQ, tokenH, u.Username, expiresAt.UnixNano(), now.UnixNano()); err != nil {
		return nil, "", time.Time{}, fmt.Errorf("login staff: insert session: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, "", time.Time{}, fmt.Errorf("login staff: commit: %w", err)
	}

	return &u, rawToken, expiresAt, nil
}

// ValidateStaffSession verifies a raw session token against staff_sessions and current staff_users state.
// Disabled accounts and expired sessions always fail validation.
func (s *Store) ValidateStaffSession(ctx context.Context, rawToken string) (*StaffUser, bool) {
	if s == nil || s.db == nil || strings.TrimSpace(rawToken) == "" {
		return nil, false
	}

	tokenH := hashToken(rawToken)
	nowNs := time.Now().UTC().UnixNano()

	var u StaffUser
	var enabledInt int
	q := s.rebind(`
		SELECT u.username, u.role, u.enabled, u.created_at_ns, u.updated_at_ns
		FROM staff_sessions s
		JOIN staff_users u ON u.username = s.username
		WHERE s.token_hash = ? AND s.expires_at_ns > ? AND u.enabled = 1
	`)
	err := s.db.QueryRowContext(ctx, q, tokenH, nowNs).Scan(
		&u.Username, &u.Role, &enabledInt, &u.CreatedAtNs, &u.UpdatedAtNs,
	)
	if err != nil {
		return nil, false
	}
	u.Enabled = enabledInt == 1
	return &u, true
}

// RevokeStaffSession deletes a session token upon logout.
func (s *Store) RevokeStaffSession(ctx context.Context, rawToken string) error {
	if s == nil || s.db == nil || strings.TrimSpace(rawToken) == "" {
		return nil
	}
	tokenH := hashToken(rawToken)
	q := s.rebind("DELETE FROM staff_sessions WHERE token_hash = ?")
	_, err := s.db.ExecContext(ctx, q, tokenH)
	return err
}

// UpdateStaffPassword updates the password for an enabled staff user after verifying currentPassword,
// revalidating the credential version under lock to prevent overwriting a concurrent reset,
// and atomically revoking all active sessions for that user.
func (s *Store) UpdateStaffPassword(ctx context.Context, username, currentPassword, newPassword string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("update password: store is closed or nil")
	}
	if err := validateStaffPassword(newPassword); err != nil {
		return err
	}

	var initialHash string
	var initialEnabled int
	var initialUpdatedAtNs int64
	readQ := s.rebind("SELECT password_hash, enabled, updated_at_ns FROM staff_users WHERE username = ?")
	if err := s.db.QueryRowContext(ctx, readQ, username).Scan(&initialHash, &initialEnabled, &initialUpdatedAtNs); err != nil {
		if err == sql.ErrNoRows {
			return ErrStaffNotFound
		}
		return fmt.Errorf("update password: query: %w", err)
	}
	if initialEnabled != 1 {
		return fmt.Errorf("account is disabled")
	}
	if !verifyPassword(currentPassword, initialHash) {
		return ErrInvalidCredentials
	}

	newHash, err := hashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("update password: %w", err)
	}

	if s.beforeSelfPwdLockFn != nil {
		s.beforeSelfPwdLockFn()
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return fmt.Errorf("update password: begin tx: %w", err)
	}
	defer cleanup()

	var lockedHash string
	var lockedEnabled int
	var lockedUpdatedAtNs int64
	lockQ := s.rebind("SELECT password_hash, enabled, updated_at_ns FROM staff_users WHERE username = ?" + s.staffRowLockSuffix())
	if err := tx.QueryRowContext(ctx, lockQ, username).Scan(&lockedHash, &lockedEnabled, &lockedUpdatedAtNs); err != nil {
		if err == sql.ErrNoRows {
			return ErrStaffNotFound
		}
		return fmt.Errorf("update password: lock query: %w", err)
	}
	if lockedEnabled != 1 {
		return fmt.Errorf("account is disabled")
	}
	if subtle.ConstantTimeCompare([]byte(lockedHash), []byte(initialHash)) != 1 || lockedUpdatedAtNs != initialUpdatedAtNs {
		return ErrConcurrentUpdate
	}

	nowNs := monotonicNowNs(lockedUpdatedAtNs)
	updQ := s.rebind("UPDATE staff_users SET password_hash = ?, updated_at_ns = ? WHERE username = ?")
	if _, err := tx.ExecContext(ctx, updQ, newHash, nowNs, username); err != nil {
		return fmt.Errorf("update password: update: %w", err)
	}

	revQ := s.rebind("DELETE FROM staff_sessions WHERE username = ?")
	if _, err := tx.ExecContext(ctx, revQ, username); err != nil {
		return fmt.Errorf("update password: revoke sessions: %w", err)
	}

	return tx.Commit()
}

// AdminResetStaffPassword resets a staff user's password and atomically revokes all their sessions.
func (s *Store) AdminResetStaffPassword(ctx context.Context, targetUsername, newPassword string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("reset password: store is closed or nil")
	}
	if err := validateStaffPassword(newPassword); err != nil {
		return err
	}

	newHash, err := hashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("reset password: %w", err)
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return fmt.Errorf("reset password: begin tx: %w", err)
	}
	defer cleanup()

	var prevUpdatedAtNs int64
	selQ := s.rebind("SELECT updated_at_ns FROM staff_users WHERE username = ?" + s.staffRowLockSuffix())
	if err := tx.QueryRowContext(ctx, selQ, targetUsername).Scan(&prevUpdatedAtNs); err != nil {
		if err == sql.ErrNoRows {
			return ErrStaffNotFound
		}
		return fmt.Errorf("reset password: query: %w", err)
	}

	nowNs := monotonicNowNs(prevUpdatedAtNs)
	updQ := s.rebind("UPDATE staff_users SET password_hash = ?, updated_at_ns = ? WHERE username = ?")
	if _, err := tx.ExecContext(ctx, updQ, newHash, nowNs, targetUsername); err != nil {
		return fmt.Errorf("reset password: update: %w", err)
	}

	revQ := s.rebind("DELETE FROM staff_sessions WHERE username = ?")
	if _, err := tx.ExecContext(ctx, revQ, targetUsername); err != nil {
		return fmt.Errorf("reset password: revoke sessions: %w", err)
	}

	return tx.Commit()
}

// CreateStaffUser creates a new ADMIN or ATTENDANT account.
func (s *Store) CreateStaffUser(ctx context.Context, username, password, role string) (*StaffUser, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("create staff: store is closed or nil")
	}

	cleanUser, err := validateUsername(username)
	if err != nil {
		return nil, err
	}
	cleanRole, err := validateRole(role)
	if err != nil {
		return nil, err
	}
	if err := validateStaffPassword(password); err != nil {
		return nil, err
	}

	pwdHash, err := hashPassword(password)
	if err != nil {
		return nil, fmt.Errorf("create staff: %w", err)
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("create staff: begin tx: %w", err)
	}
	defer cleanup()

	var exists int
	if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(1) FROM staff_users WHERE username = ?"), cleanUser).Scan(&exists); err != nil {
		return nil, fmt.Errorf("create staff: check existing: %w", err)
	}
	if exists > 0 {
		return nil, ErrStaffExists
	}

	nowNs := time.Now().UTC().UnixNano()
	q := s.rebind(`
		INSERT INTO staff_users (username, password_hash, role, enabled, created_at_ns, updated_at_ns)
		VALUES (?, ?, ?, 1, ?, ?)
	`)
	if _, err := tx.ExecContext(ctx, q, cleanUser, pwdHash, cleanRole, nowNs, nowNs); err != nil {
		return nil, fmt.Errorf("create staff: insert: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create staff: commit: %w", err)
	}

	return &StaffUser{
		Username:       cleanUser,
		Role:           cleanRole,
		Enabled:        true,
		AssignedKiosks: []string{},
		CreatedAtNs:    nowNs,
		UpdatedAtNs:    nowNs,
	}, nil
}

// SetStaffEnabled enables or disables a staff account.
// Disabling the final enabled ADMIN is rejected; disabling any account atomically revokes all its sessions.
func (s *Store) SetStaffEnabled(ctx context.Context, targetUsername string, enabled bool) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("set staff enabled: store is closed or nil")
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return fmt.Errorf("set staff enabled: begin tx: %w", err)
	}
	defer cleanup()

	var role string
	var currentEnabledInt int
	var prevUpdatedAtNs int64
	selQ := s.rebind("SELECT role, enabled, updated_at_ns FROM staff_users WHERE username = ?" + s.staffRowLockSuffix())
	if err := tx.QueryRowContext(ctx, selQ, targetUsername).Scan(&role, &currentEnabledInt, &prevUpdatedAtNs); err != nil {
		if err == sql.ErrNoRows {
			return ErrStaffNotFound
		}
		return fmt.Errorf("set staff enabled: query: %w", err)
	}

	if !enabled && role == StaffRoleAdmin && currentEnabledInt == 1 {
		var otherAdmins int
		cntQ := s.rebind("SELECT COUNT(1) FROM staff_users WHERE role = 'ADMIN' AND enabled = 1 AND username != ?")
		if err := tx.QueryRowContext(ctx, cntQ, targetUsername).Scan(&otherAdmins); err != nil {
			return fmt.Errorf("set staff enabled: count admins: %w", err)
		}
		if otherAdmins == 0 {
			return ErrLastEnabledAdmin
		}
	}

	nowNs := monotonicNowNs(prevUpdatedAtNs)
	updQ := s.rebind("UPDATE staff_users SET enabled = ?, updated_at_ns = ? WHERE username = ?")
	if _, err := tx.ExecContext(ctx, updQ, boolToInt(enabled), nowNs, targetUsername); err != nil {
		return fmt.Errorf("set staff enabled: update: %w", err)
	}

	if !enabled {
		revQ := s.rebind("DELETE FROM staff_sessions WHERE username = ?")
		if _, err := tx.ExecContext(ctx, revQ, targetUsername); err != nil {
			return fmt.Errorf("set staff enabled: revoke sessions: %w", err)
		}
	}

	return tx.Commit()
}

// UpdateStaffRole changes a staff user's role, preventing demotion of the final enabled ADMIN,
// and atomically revokes all active sessions for the user when the role changes.
func (s *Store) UpdateStaffRole(ctx context.Context, targetUsername, newRole string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("update staff role: store is closed or nil")
	}
	cleanRole, err := validateRole(newRole)
	if err != nil {
		return err
	}

	tx, cleanup, err := s.beginSerializedStaffTx(ctx)
	if err != nil {
		return fmt.Errorf("update staff role: begin tx: %w", err)
	}
	defer cleanup()

	var currentRole string
	var enabledInt int
	var prevUpdatedAtNs int64
	selQ := s.rebind("SELECT role, enabled, updated_at_ns FROM staff_users WHERE username = ?" + s.staffRowLockSuffix())
	if err := tx.QueryRowContext(ctx, selQ, targetUsername).Scan(&currentRole, &enabledInt, &prevUpdatedAtNs); err != nil {
		if err == sql.ErrNoRows {
			return ErrStaffNotFound
		}
		return fmt.Errorf("update staff role: query: %w", err)
	}

	if currentRole == StaffRoleAdmin && cleanRole != StaffRoleAdmin && enabledInt == 1 {
		var otherAdmins int
		cntQ := s.rebind("SELECT COUNT(1) FROM staff_users WHERE role = 'ADMIN' AND enabled = 1 AND username != ?")
		if err := tx.QueryRowContext(ctx, cntQ, targetUsername).Scan(&otherAdmins); err != nil {
			return fmt.Errorf("update staff role: count admins: %w", err)
		}
		if otherAdmins == 0 {
			return ErrLastEnabledAdmin
		}
	}

	nowNs := monotonicNowNs(prevUpdatedAtNs)
	updQ := s.rebind("UPDATE staff_users SET role = ?, updated_at_ns = ? WHERE username = ?")
	if _, err := tx.ExecContext(ctx, updQ, cleanRole, nowNs, targetUsername); err != nil {
		return fmt.Errorf("update staff role: update: %w", err)
	}

	if cleanRole != currentRole {
		revQ := s.rebind("DELETE FROM staff_sessions WHERE username = ?")
		if _, err := tx.ExecContext(ctx, revQ, targetUsername); err != nil {
			return fmt.Errorf("update staff role: revoke sessions: %w", err)
		}
	}

	return tx.Commit()
}

// ListStaffUsers returns all staff users (excluding password hashes) along with their assigned kiosk IDs.
func (s *Store) ListStaffUsers(ctx context.Context) ([]StaffUser, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("list staff: store is closed or nil")
	}

	rows, err := s.db.QueryContext(ctx, "SELECT username, role, enabled, created_at_ns, updated_at_ns FROM staff_users ORDER BY role ASC, username ASC")
	if err != nil {
		return nil, fmt.Errorf("list staff: %w", err)
	}
	defer rows.Close()

	users := []StaffUser{}
	for rows.Next() {
		var u StaffUser
		var enabledInt int
		if err := rows.Scan(&u.Username, &u.Role, &enabledInt, &u.CreatedAtNs, &u.UpdatedAtNs); err != nil {
			return nil, fmt.Errorf("list staff: scan: %w", err)
		}
		u.Enabled = enabledInt == 1
		u.AssignedKiosks = []string{}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list staff: rows: %w", err)
	}

	assignRows, err := s.db.QueryContext(ctx, "SELECT username, kiosk_id FROM attendant_kiosks ORDER BY kiosk_id ASC")
	if err != nil {
		return nil, fmt.Errorf("list staff assignments: %w", err)
	}
	defer assignRows.Close()

	assignMap := make(map[string][]string)
	for assignRows.Next() {
		var uname, kid string
		if err := assignRows.Scan(&uname, &kid); err != nil {
			return nil, fmt.Errorf("list staff assignments: scan: %w", err)
		}
		assignMap[uname] = append(assignMap[uname], kid)
	}
	if err := assignRows.Err(); err != nil {
		return nil, fmt.Errorf("list staff assignments: rows: %w", err)
	}

	for i := range users {
		if ks, ok := assignMap[users[i].Username]; ok {
			users[i].AssignedKiosks = ks
		}
	}

	return users, nil
}

// ListKiosks returns all registered kiosks ordered by kiosk_id.
func (s *Store) ListKiosks(ctx context.Context) ([]Kiosk, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("list kiosks: store is closed or nil")
	}

	rows, err := s.db.QueryContext(ctx, "SELECT kiosk_id, display_name, location, enabled, created_at_ns, updated_at_ns FROM kiosks ORDER BY kiosk_id ASC")
	if err != nil {
		return nil, fmt.Errorf("list kiosks: %w", err)
	}
	defer rows.Close()

	kiosks := []Kiosk{}
	for rows.Next() {
		var k Kiosk
		var enabledInt int
		if err := rows.Scan(&k.KioskID, &k.DisplayName, &k.Location, &enabledInt, &k.CreatedAtNs, &k.UpdatedAtNs); err != nil {
			return nil, fmt.Errorf("list kiosks: scan: %w", err)
		}
		k.Enabled = enabledInt == 1
		kiosks = append(kiosks, k)
	}
	return kiosks, rows.Err()
}

// CreateKiosk registers a new kiosk in the registry.
func (s *Store) CreateKiosk(ctx context.Context, kioskID, displayName, location string, enabled bool) (*Kiosk, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("create kiosk: store is closed or nil")
	}

	cleanID, err := validateKioskID(kioskID)
	if err != nil {
		return nil, err
	}
	cleanName := strings.TrimSpace(displayName)
	if cleanName == "" {
		return nil, fmt.Errorf("display_name is required")
	}
	cleanLoc := strings.TrimSpace(location)

	nowNs := time.Now().UTC().UnixNano()
	q := s.rebind(`
		INSERT INTO kiosks (kiosk_id, display_name, location, enabled, created_at_ns, updated_at_ns)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(kiosk_id) DO NOTHING
	`)
	res, err := s.db.ExecContext(ctx, q, cleanID, cleanName, cleanLoc, boolToInt(enabled), nowNs, nowNs)
	if err != nil {
		return nil, fmt.Errorf("create kiosk: insert: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nil, ErrKioskExists
	}

	return &Kiosk{
		KioskID:     cleanID,
		DisplayName: cleanName,
		Location:    cleanLoc,
		Enabled:     enabled,
		CreatedAtNs: nowNs,
		UpdatedAtNs: nowNs,
	}, nil
}

// UpdateKiosk updates display metadata and enabled flag for an existing kiosk.
func (s *Store) UpdateKiosk(ctx context.Context, kioskID, displayName, location string, enabled bool) (*Kiosk, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("update kiosk: store is closed or nil")
	}

	cleanName := strings.TrimSpace(displayName)
	if cleanName == "" {
		return nil, fmt.Errorf("display_name is required")
	}
	cleanLoc := strings.TrimSpace(location)

	nowNs := time.Now().UTC().UnixNano()
	q := s.rebind("UPDATE kiosks SET display_name = ?, location = ?, enabled = ?, updated_at_ns = ? WHERE kiosk_id = ?")
	res, err := s.db.ExecContext(ctx, q, cleanName, cleanLoc, boolToInt(enabled), nowNs, kioskID)
	if err != nil {
		return nil, fmt.Errorf("update kiosk: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nil, ErrKioskNotFound
	}

	var k Kiosk
	var enabledInt int
	selQ := s.rebind("SELECT kiosk_id, display_name, location, enabled, created_at_ns, updated_at_ns FROM kiosks WHERE kiosk_id = ?")
	if err := s.db.QueryRowContext(ctx, selQ, kioskID).Scan(&k.KioskID, &k.DisplayName, &k.Location, &enabledInt, &k.CreatedAtNs, &k.UpdatedAtNs); err != nil {
		return nil, fmt.Errorf("update kiosk: fetch: %w", err)
	}
	k.Enabled = enabledInt == 1
	return &k, nil
}

// SetStaffKiosks atomically replaces all kiosk assignments for a staff user.
func (s *Store) SetStaffKiosks(ctx context.Context, username string, kioskIDs []string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("set staff kiosks: store is closed or nil")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set staff kiosks: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	userQ := s.rebind("SELECT COUNT(1) FROM staff_users WHERE username = ?")
	if err := tx.QueryRowContext(ctx, userQ, username).Scan(&exists); err != nil {
		return fmt.Errorf("set staff kiosks: check user: %w", err)
	}
	if exists == 0 {
		return ErrStaffNotFound
	}

	delQ := s.rebind("DELETE FROM attendant_kiosks WHERE username = ?")
	if _, err := tx.ExecContext(ctx, delQ, username); err != nil {
		return fmt.Errorf("set staff kiosks: clear old: %w", err)
	}

	seen := make(map[string]bool)
	nowNs := time.Now().UTC().UnixNano()
	kioskCheckQ := s.rebind("SELECT COUNT(1) FROM kiosks WHERE kiosk_id = ?")
	insQ := s.rebind("INSERT INTO attendant_kiosks (username, kiosk_id, created_at_ns) VALUES (?, ?, ?)")

	for _, rawID := range kioskIDs {
		kid := strings.TrimSpace(rawID)
		if kid == "" || seen[kid] {
			continue
		}
		seen[kid] = true

		var kExists int
		if err := tx.QueryRowContext(ctx, kioskCheckQ, kid).Scan(&kExists); err != nil {
			return fmt.Errorf("set staff kiosks: check kiosk: %w", err)
		}
		if kExists == 0 {
			return fmt.Errorf("%w: %s", ErrKioskNotFound, kid)
		}

		if _, err := tx.ExecContext(ctx, insQ, username, kid, nowNs); err != nil {
			return fmt.Errorf("set staff kiosks: insert: %w", err)
		}
	}

	return tx.Commit()
}

// AssignKioskToStaff assigns a single kiosk to a staff user.
func (s *Store) AssignKioskToStaff(ctx context.Context, username, kioskID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("assign kiosk: store is closed or nil")
	}

	var uExists int
	if err := s.db.QueryRowContext(ctx, s.rebind("SELECT COUNT(1) FROM staff_users WHERE username = ?"), username).Scan(&uExists); err != nil {
		return fmt.Errorf("assign kiosk: check user: %w", err)
	}
	if uExists == 0 {
		return ErrStaffNotFound
	}

	var kExists int
	if err := s.db.QueryRowContext(ctx, s.rebind("SELECT COUNT(1) FROM kiosks WHERE kiosk_id = ?"), kioskID).Scan(&kExists); err != nil {
		return fmt.Errorf("assign kiosk: check kiosk: %w", err)
	}
	if kExists == 0 {
		return ErrKioskNotFound
	}

	nowNs := time.Now().UTC().UnixNano()
	q := s.rebind("INSERT INTO attendant_kiosks (username, kiosk_id, created_at_ns) VALUES (?, ?, ?) ON CONFLICT(username, kiosk_id) DO NOTHING")
	_, err := s.db.ExecContext(ctx, q, username, kioskID, nowNs)
	return err
}

// UnassignKioskFromStaff removes a kiosk assignment from a staff user.
func (s *Store) UnassignKioskFromStaff(ctx context.Context, username, kioskID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("unassign kiosk: store is closed or nil")
	}
	q := s.rebind("DELETE FROM attendant_kiosks WHERE username = ? AND kiosk_id = ?")
	res, err := s.db.ExecContext(ctx, q, username, kioskID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrKioskNotFound
	}
	return nil
}

// GetStaffAssignedKiosks returns enabled kiosks currently assigned to an enabled staff user.
func (s *Store) GetStaffAssignedKiosks(ctx context.Context, username string) ([]Kiosk, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("get assigned kiosks: store is closed or nil")
	}

	q := s.rebind(`
		SELECT k.kiosk_id, k.display_name, k.location, k.enabled, k.created_at_ns, k.updated_at_ns
		FROM attendant_kiosks ak
		JOIN staff_users u ON u.username = ak.username
		JOIN kiosks k ON k.kiosk_id = ak.kiosk_id
		WHERE ak.username = ? AND u.enabled = 1 AND k.enabled = 1
		ORDER BY k.kiosk_id ASC
	`)
	rows, err := s.db.QueryContext(ctx, q, username)
	if err != nil {
		return nil, fmt.Errorf("get assigned kiosks: %w", err)
	}
	defer rows.Close()

	kiosks := []Kiosk{}
	for rows.Next() {
		var k Kiosk
		var enabledInt int
		if err := rows.Scan(&k.KioskID, &k.DisplayName, &k.Location, &enabledInt, &k.CreatedAtNs, &k.UpdatedAtNs); err != nil {
			return nil, fmt.Errorf("get assigned kiosks: scan: %w", err)
		}
		k.Enabled = enabledInt == 1
		kiosks = append(kiosks, k)
	}
	return kiosks, rows.Err()
}

// IsKioskAssignedToStaff checks current database state to verify whether an enabled staff user
// is assigned to an enabled kiosk.
func (s *Store) IsKioskAssignedToStaff(ctx context.Context, username, kioskID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("check kiosk assignment: store is closed or nil")
	}
	var count int
	q := s.rebind(`
		SELECT COUNT(1)
		FROM attendant_kiosks ak
		JOIN staff_users u ON u.username = ak.username
		JOIN kiosks k ON k.kiosk_id = ak.kiosk_id
		WHERE ak.username = ? AND ak.kiosk_id = ? AND u.enabled = 1 AND k.enabled = 1
	`)
	if err := s.db.QueryRowContext(ctx, q, username, kioskID).Scan(&count); err != nil {
		return false, fmt.Errorf("check kiosk assignment: %w", err)
	}
	return count > 0, nil
}
