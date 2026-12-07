package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "staff_test.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStaffAuth_CutoverFromLegacyAdminTables(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cutover.db")

	// 1. Seed a legacy SQLite database with admin_users & admin_sessions
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	legacyHash, err := hashPassword("legacyStrongPass123")
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	nowNs := time.Now().UTC().UnixNano()
	_, err = rawDB.Exec(`
		CREATE TABLE admin_users (
			username TEXT PRIMARY KEY,
			password_hash TEXT NOT NULL,
			created_at_ns BIGINT NOT NULL,
			updated_at_ns BIGINT NOT NULL
		);
		CREATE TABLE admin_sessions (
			token_hash TEXT PRIMARY KEY,
			username TEXT NOT NULL REFERENCES admin_users(username) ON DELETE CASCADE,
			expires_at_ns BIGINT NOT NULL,
			created_at_ns BIGINT NOT NULL
		);
	`)
	if err != nil {
		t.Fatalf("create legacy tables: %v", err)
	}
	_, err = rawDB.Exec("INSERT INTO admin_users (username, password_hash, created_at_ns, updated_at_ns) VALUES (?, ?, ?, ?)",
		"legacyadmin", legacyHash, nowNs, nowNs)
	if err != nil {
		t.Fatalf("insert legacy admin: %v", err)
	}
	_, err = rawDB.Exec("INSERT INTO admin_sessions (token_hash, username, expires_at_ns, created_at_ns) VALUES (?, ?, ?, ?)",
		hashToken("old-session-token"), "legacyadmin", nowNs+int64(time.Hour), nowNs)
	if err != nil {
		t.Fatalf("insert legacy session: %v", err)
	}
	_ = rawDB.Close()

	// 2. Open with Store -> triggers controlled one-time cutover
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Store Open after legacy db failed: %v", err)
	}
	defer s.Close()

	// 3. Existing admin account & password hash must be preserved as enabled ADMIN
	u, _, _, err := s.LoginStaff(ctx, "legacyadmin", "legacyStrongPass123")
	if err != nil || u == nil {
		t.Fatalf("expected legacyadmin to authenticate after cutover, err=%v", err)
	}
	if u.Role != StaffRoleAdmin || !u.Enabled {
		t.Fatalf("expected role=ADMIN enabled=true, got role=%s enabled=%v", u.Role, u.Enabled)
	}

	// 4. Old sessions must be revoked / not valid
	if _, err := s.ValidateStaffSession(ctx, "old-session-token"); err == nil {
		t.Fatalf("expected legacy session token to be invalid after cutover")
	}

	// 5. Superseded tables must be dropped
	for _, tbl := range []string{"admin_users", "admin_sessions"} {
		var cnt int
		if err := s.db.QueryRow("SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&cnt); err != nil {
			t.Fatalf("check table %s: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("expected superseded table %s to be dropped", tbl)
		}
	}
}

func TestStaffAuth_PasswordPolicyAndBootstrap(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Reject < 12 chars
	if err := s.BootstrapStaffAdmin(ctx, "admin", "short11char"); err == nil {
		t.Fatalf("expected error for password < 12 chars")
	}
	// Reject > 72 bytes
	if err := s.BootstrapStaffAdmin(ctx, "admin", strings.Repeat("a", 73)); err == nil {
		t.Fatalf("expected error for password > 72 bytes")
	}
	// Valid bootstrap
	if err := s.BootstrapStaffAdmin(ctx, "admin", "ValidAdminPass123"); err != nil {
		t.Fatalf("BootstrapStaffAdmin failed: %v", err)
	}

	// Bootstrap must not overwrite existing admin
	if err := s.BootstrapStaffAdmin(ctx, "otheradmin", "AnotherValidPass123"); err != nil {
		t.Fatalf("second BootstrapStaffAdmin should be a no-op, got: %v", err)
	}
	if _, _, _, err := s.LoginStaff(ctx, "otheradmin", "AnotherValidPass123"); err == nil {
		t.Fatalf("existing admin should not be overwritten or supplemented by bootstrap")
	}
	if _, _, _, err := s.LoginStaff(ctx, "admin", "ValidAdminPass123"); err != nil {
		t.Fatalf("original admin password should remain intact: %v", err)
	}
}

func TestStaffAuth_FinalAdminProtectionAndSessionRevocation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.BootstrapStaffAdmin(ctx, "admin1", "AdminOnePass123!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}

	// Cannot disable or demote final enabled admin
	if err := s.SetStaffEnabled(ctx, "admin1", false); !errors.Is(err, ErrLastEnabledAdmin) {
		t.Fatalf("expected ErrLastEnabledAdmin on disable, got %v", err)
	}
	if err := s.UpdateStaffRole(ctx, "admin1", StaffRoleAttendant); !errors.Is(err, ErrLastEnabledAdmin) {
		t.Fatalf("expected ErrLastEnabledAdmin on demote, got %v", err)
	}

	// Create second admin -> now disabling admin1 is permitted and revokes admin1's sessions
	if _, err := s.CreateStaffUser(ctx, "admin2", "AdminTwoPass123!", StaffRoleAdmin); err != nil {
		t.Fatalf("CreateStaffUser admin2: %v", err)
	}
	_, tok1, _, err := s.LoginStaff(ctx, "admin1", "AdminOnePass123!")
	if err != nil {
		t.Fatalf("LoginStaff admin1: %v", err)
	}
	if _, err := s.ValidateStaffSession(ctx, tok1); err != nil {
		t.Fatalf("expected tok1 to be valid: %v", err)
	}

	if err := s.SetStaffEnabled(ctx, "admin1", false); err != nil {
		t.Fatalf("expected disabling admin1 to succeed when admin2 exists, got %v", err)
	}
	if _, err := s.ValidateStaffSession(ctx, tok1); err == nil {
		t.Fatalf("expected tok1 to be revoked when admin1 disabled")
	}
	if _, _, _, err := s.LoginStaff(ctx, "admin1", "AdminOnePass123!"); err == nil {
		t.Fatalf("disabled user should not authenticate")
	}

	// Now admin2 is the final enabled admin -> cannot disable admin2
	if err := s.SetStaffEnabled(ctx, "admin2", false); !errors.Is(err, ErrLastEnabledAdmin) {
		t.Fatalf("expected ErrLastEnabledAdmin for admin2, got %v", err)
	}

	// Admin password reset revokes target user's sessions
	att, err := s.CreateStaffUser(ctx, "att1", "AttendantPass123!", StaffRoleAttendant)
	if err != nil || att.Role != StaffRoleAttendant {
		t.Fatalf("CreateStaffUser att1: %v", err)
	}
	_, attTok, _, err := s.LoginStaff(ctx, "att1", "AttendantPass123!")
	if err != nil {
		t.Fatalf("LoginStaff att1: %v", err)
	}
	if err := s.AdminResetStaffPassword(ctx, "att1", "NewAttendantPass123!"); err != nil {
		t.Fatalf("AdminResetStaffPassword: %v", err)
	}
	if _, err := s.ValidateStaffSession(ctx, attTok); err == nil {
		t.Fatalf("expected att1 session to be revoked after admin password reset")
	}
}

func TestStaffAuth_KioskRegistryConstraintsAndTransactions(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.BootstrapStaffAdmin(ctx, "admin", "AdminPass12345!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := s.CreateStaffUser(ctx, "att1", "AttendantPass123!", StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}

	// SQL role constraint check
	nowNs := time.Now().UTC().UnixNano()
	if _, err := s.db.ExecContext(ctx, s.rebind("INSERT INTO staff_users (username, password_hash, role, enabled, created_at_ns, updated_at_ns) VALUES (?, ?, 'SUPERUSER', 1, ?, ?)"),
		"badrole", "hash", nowNs, nowNs); err == nil {
		t.Fatalf("expected SQL CHECK constraint to reject invalid role SUPERUSER")
	}

	// Register kiosks
	if _, err := s.CreateKiosk(ctx, "kiosk-01", "Library 1", "Ground Floor", true); err != nil {
		t.Fatalf("CreateKiosk 01: %v", err)
	}
	if _, err := s.CreateKiosk(ctx, "kiosk-02", "Hostel A", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk 02: %v", err)
	}

	// Assign kiosk-01
	if err := s.SetStaffKiosks(ctx, "att1", []string{"kiosk-01"}); err != nil {
		t.Fatalf("SetStaffKiosks: %v", err)
	}
	assigned, err := s.IsKioskAssignedToStaff(ctx, "att1", "kiosk-01")
	if err != nil || !assigned {
		t.Fatalf("expected kiosk-01 assigned to att1")
	}

	// Transactional failure: including a nonexistent kiosk must roll back and keep kiosk-01
	if err := s.SetStaffKiosks(ctx, "att1", []string{"kiosk-02", "nonexistent-kiosk"}); !errors.Is(err, ErrKioskNotFound) {
		t.Fatalf("expected ErrKioskNotFound, got %v", err)
	}
	stillAssigned, err := s.IsKioskAssignedToStaff(ctx, "att1", "kiosk-01")
	if err != nil || !stillAssigned {
		t.Fatalf("expected kiosk-01 to remain assigned after rolled-back SetStaffKiosks")
	}
	notAssigned, _ := s.IsKioskAssignedToStaff(ctx, "att1", "kiosk-02")
	if notAssigned {
		t.Fatalf("expected kiosk-02 NOT to be assigned after rolled-back SetStaffKiosks")
	}

	// Disabling kiosk reflects in IsKioskAssignedToStaff
	if _, err := s.UpdateKiosk(ctx, "kiosk-01", "Library 1", "Ground Floor", false); err != nil {
		t.Fatalf("UpdateKiosk: %v", err)
	}
	assignedAfterDisable, err := s.IsKioskAssignedToStaff(ctx, "att1", "kiosk-01")
	if err != nil || assignedAfterDisable {
		t.Fatalf("expected disabled kiosk not to be returned as active assignment")
	}
}

func TestStaffAuth_ConcurrentLoginAndPasswordReset(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.BootstrapStaffAdmin(ctx, "admin", "InitialAdminPass123!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}

	// Simulate an admin password reset occurring after bcrypt verification but before session insertion
	s.beforeLoginLockFn = func() {
		if err := s.AdminResetStaffPassword(ctx, "admin", "ResetAdminPass123!"); err != nil {
			t.Fatalf("concurrent AdminResetStaffPassword: %v", err)
		}
	}

	if _, token, _, err := s.LoginStaff(ctx, "admin", "InitialAdminPass123!"); !errors.Is(err, ErrInvalidCredentials) || token != "" {
		t.Fatalf("expected ErrInvalidCredentials when password reset races login, got err=%v token=%q", err, token)
	}
	s.beforeLoginLockFn = nil

	// New password must succeed
	if _, token, _, err := s.LoginStaff(ctx, "admin", "ResetAdminPass123!"); err != nil || token == "" {
		t.Fatalf("expected login with new password to succeed, got err=%v", err)
	}
}

func TestStaffAuth_ConcurrentLoginAndDisableEnable(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.BootstrapStaffAdmin(ctx, "admin", "AdminPass12345!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := s.CreateStaffUser(ctx, "att1", "AttendantPass123!", StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}

	// Account disabled between bcrypt verification and session insertion
	s.beforeLoginLockFn = func() {
		if err := s.SetStaffEnabled(ctx, "att1", false); err != nil {
			t.Fatalf("concurrent SetStaffEnabled(false): %v", err)
		}
	}
	if _, token, _, err := s.LoginStaff(ctx, "att1", "AttendantPass123!"); !errors.Is(err, ErrInvalidCredentials) || token != "" {
		t.Fatalf("expected ErrInvalidCredentials when account disabled during login, got err=%v", err)
	}
	s.beforeLoginLockFn = nil

	// Re-enable -> login succeeds
	if err := s.SetStaffEnabled(ctx, "att1", true); err != nil {
		t.Fatalf("SetStaffEnabled(true): %v", err)
	}
	if _, token, _, err := s.LoginStaff(ctx, "att1", "AttendantPass123!"); err != nil || token == "" {
		t.Fatalf("expected login to succeed after re-enable, got err=%v", err)
	}
}

func TestStaffAuth_ConcurrentSelfPasswordChangeAndAdminReset(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.BootstrapStaffAdmin(ctx, "admin", "AdminPass12345!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := s.CreateStaffUser(ctx, "att1", "OldAttendantPass123!", StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}

	// Admin resets password after self-service verifies old password, before self-service writes
	s.beforeSelfPwdLockFn = func() {
		if err := s.AdminResetStaffPassword(ctx, "att1", "AdminResetPass123!"); err != nil {
			t.Fatalf("concurrent AdminResetStaffPassword: %v", err)
		}
	}

	if err := s.UpdateStaffPassword(ctx, "att1", "OldAttendantPass123!", "SelfNewPass123!"); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("expected ErrConcurrentUpdate, got %v", err)
	}
	s.beforeSelfPwdLockFn = nil

	// Admin-reset password must remain intact; self-service password must NOT overwrite it
	if _, _, _, err := s.LoginStaff(ctx, "att1", "SelfNewPass123!"); err == nil {
		t.Fatalf("self-service password must not have overwritten admin reset")
	}
	if _, _, _, err := s.LoginStaff(ctx, "att1", "AdminResetPass123!"); err != nil {
		t.Fatalf("admin-reset password should remain valid, got %v", err)
	}
}

func TestStaffAuth_BootstrapUsernameConflict(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.CreateStaffUser(ctx, "admin", "AttendantPass123!", StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}
	if err := s.BootstrapStaffAdmin(ctx, "admin", "BootstrapAdminPass123!"); !errors.Is(err, ErrStaffExists) {
		t.Fatalf("expected ErrStaffExists when bootstrap username conflicts with attendant, got %v", err)
	}
}

func TestStaffAuth_RoleChangeRevokesSessions(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if err := s.BootstrapStaffAdmin(ctx, "admin", "AdminPass12345!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := s.CreateStaffUser(ctx, "user1", "UserStrongPass123!", StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}

	_, tok, _, err := s.LoginStaff(ctx, "user1", "UserStrongPass123!")
	if err != nil {
		t.Fatalf("LoginStaff: %v", err)
	}
	if _, err := s.ValidateStaffSession(ctx, tok); err != nil {
		t.Fatalf("expected session valid before role change: %v", err)
	}

	if err := s.UpdateStaffRole(ctx, "user1", StaffRoleAdmin); err != nil {
		t.Fatalf("UpdateStaffRole: %v", err)
	}
	if _, err := s.ValidateStaffSession(ctx, tok); err == nil {
		t.Fatalf("expected session to be revoked after role change")
	}

	// RevokeStaffSession edge cases
	if err := s.RevokeStaffSession(ctx, "   "); err != nil {
		t.Fatalf("expected empty token revocation to be idempotent nil, got %v", err)
	}
	if err := s.RevokeStaffSession(ctx, "nonexistent-token"); err != nil {
		t.Fatalf("expected nonexistent token revocation on healthy DB to be idempotent nil, got %v", err)
	}
	var nilStore *Store
	if err := nilStore.RevokeStaffSession(ctx, "valid-token"); err == nil {
		t.Fatalf("expected nil store revocation with nonempty token to fail")
	}
}

func TestStaffAuth_CutoverConflictAbortsTransactionally(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cutover_conflict.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}

	hash1, _ := hashPassword("PasswordOne123!")
	hash2, _ := hashPassword("PasswordTwo123!")
	nowNs := time.Now().UTC().UnixNano()

	_, err = rawDB.Exec(`
		CREATE TABLE admin_users (username TEXT PRIMARY KEY, password_hash TEXT NOT NULL, created_at_ns BIGINT NOT NULL, updated_at_ns BIGINT NOT NULL);
		CREATE TABLE admin_sessions (token_hash TEXT PRIMARY KEY, username TEXT NOT NULL, expires_at_ns BIGINT NOT NULL, created_at_ns BIGINT NOT NULL);
		CREATE TABLE staff_users (username TEXT PRIMARY KEY, password_hash TEXT NOT NULL, role TEXT NOT NULL CHECK (role IN ('ADMIN', 'ATTENDANT')), enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)), created_at_ns BIGINT NOT NULL, updated_at_ns BIGINT NOT NULL);
	`)
	if err != nil {
		t.Fatalf("create tables: %v", err)
	}
	_, _ = rawDB.Exec("INSERT INTO admin_users VALUES ('admin', ?, ?, ?)", hash1, nowNs, nowNs)
	_, _ = rawDB.Exec("INSERT INTO staff_users VALUES ('admin', ?, 'ATTENDANT', 1, ?, ?)", hash2, nowNs, nowNs)
	_ = rawDB.Close()

	// Open must fail closed due to conflicting target row
	if s, err := Open(dbPath); err == nil {
		_ = s.Close()
		t.Fatalf("expected Open to fail on conflicting cutover target row")
	}

	// Verify transaction rolled back cleanly (admin_users still intact)
	verifyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen raw sqlite: %v", err)
	}
	defer verifyDB.Close()

	var cnt int
	if err := verifyDB.QueryRow("SELECT COUNT(1) FROM admin_users").Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("expected admin_users to remain intact after rollback, cnt=%d err=%v", cnt, err)
	}
}

func TestStaffAuth_RejectsLegacySHA256Hash(t *testing.T) {
	if verifyPassword("anypassword", "$sha256$10000$somesalt$deadbeef") {
		t.Fatalf("expected legacy $sha256$ hash to be rejected")
	}
}
