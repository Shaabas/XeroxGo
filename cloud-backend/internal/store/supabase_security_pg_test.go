package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
	"xeroxgo/pkg/contracts"
)

func loadMigrationSQL(t *testing.T, relPath string) string {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "..", "..", relPath),
		filepath.Join("..", "..", relPath),
		relPath,
	}
	for _, p := range candidates {
		b, err := os.ReadFile(p)
		if err == nil {
			return string(b)
		}
	}
	t.Fatalf("could not locate %s", relPath)
	return ""
}

func execMust(t *testing.T, db *sql.DB, ctx context.Context, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec %q failed: %v", query, err)
	}
}

func assertInsufficientPrivilege(t *testing.T, err error, contextMsg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected insufficient_privilege (42501), got nil", contextMsg)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("%s: expected PostgreSQL SQLSTATE 42501 (insufficient_privilege), got %T: %v", contextMsg, err, err)
	}
}

func replacePostgresDBName(t *testing.T, rawURI, dbName string) string {
	t.Helper()
	u, err := url.Parse(rawURI)
	if err != nil {
		t.Fatalf("parse postgres URI: %v", err)
	}
	u.Path = "/" + dbName
	return u.String()
}

func TestPostgresSecurity_HardeningMigrationAndFutureObjects(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	db := s.db

	// Ensure all 20 production application tables exist in this fixture.
	extraTablesSQL := `
CREATE TABLE IF NOT EXISTS pricing_tiers (
    id TEXT PRIMARY KEY,
    min_pages INTEGER NOT NULL CHECK (min_pages > 0),
    max_pages INTEGER NOT NULL CHECK (max_pages >= min_pages),
    bw_discount_percent NUMERIC(5,2) NOT NULL DEFAULT 0.0,
    color_discount_percent NUMERIC(5,2) NOT NULL DEFAULT 0.0,
    updated_at_ns BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS recovery_records (
    recovery_id TEXT PRIMARY KEY,
    created_at_ns BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sheet_tariff_state (
    id INTEGER PRIMARY KEY,
    updated_at_ns BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sheet_tariff_versions (
    version_id TEXT PRIMARY KEY,
    created_at_ns BIGINT NOT NULL DEFAULT 0
);
`
	execMust(t, db, ctx, extraTablesSQL)

	allCanonicalTables := []string{
		"orders", "order_documents", "pin_reservations", "pin_rate_limits",
		"print_configs", "pricing", "pricing_tiers", "payment_webhooks",
		"job_progress", "ads", "staff_users", "staff_sessions",
		"kiosks", "attendant_kiosks", "kiosk_maintenance", "conversions", "document_artifacts", "kiosk_sessions",
		"payments", "dispatch_intents", "payment_attempts", "recovery_records",
		"sheet_tariff_state", "sheet_tariff_versions",
		"customer_drafts", "draft_documents", "draft_upload_attempts", "draft_submissions", "draft_source_pdfs",
	}

	// 1. Create representative anon and authenticated roles + realistic Supabase permissive defaults
	setupRolesSQL := `
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        CREATE ROLE anon NOLOGIN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        CREATE ROLE authenticated NOLOGIN;
    END IF;
END $$;
GRANT USAGE ON SCHEMA public TO anon, authenticated;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public GRANT ALL ON TABLES TO anon, authenticated;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public GRANT ALL ON SEQUENCES TO anon, authenticated;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public GRANT ALL ON FUNCTIONS TO anon, authenticated;
`
	execMust(t, db, ctx, setupRolesSQL)

	for _, tbl := range allCanonicalTables {
		execMust(t, db, ctx, fmt.Sprintf("ALTER TABLE public.%s DISABLE ROW LEVEL SECURITY", tbl))
		execMust(t, db, ctx, fmt.Sprintf("GRANT ALL ON TABLE public.%s TO anon, authenticated", tbl))
	}

	// 2. Verify normal Open() does NOT automatically harden existing production-style tables
	pgURI := os.Getenv("XEROXGO_TEST_POSTGRES_URL")
	if pgURI == "" {
		pgURI = os.Getenv("POSTGRES_TEST_URL")
	}
	sExisting, err := Open(pgURI)
	if err != nil {
		t.Fatalf("Open against existing unhardened database failed: %v", err)
	}
	_ = sExisting.Close()

	var preMigRLS bool
	if err := db.QueryRowContext(ctx, "SELECT relrowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname='public' AND c.relname='orders'").Scan(&preMigRLS); err != nil {
		t.Fatalf("check pre-migration RLS: %v", err)
	}
	if preMigRLS {
		t.Fatalf("normal Open() must NOT automatically enable RLS on existing production tables")
	}

	// 3. Seed existing application records before hardening
	if err := s.SetDetailedPricing(ctx, 300, 500, 800, 1000, true); err != nil {
		t.Fatalf("seed pricing: %v", err)
	}
	orderID := fmt.Sprintf("sec-order-%d", time.Now().UnixNano())
	jobID := fmt.Sprintf("sec-job-%d", time.Now().UnixNano())
	if err := s.CreateOrder(ctx, Order{
		OrderID: orderID,
		Command: contracts.PrintJobCommand{
			JobID:          jobID,
			KioskID:        "kiosk-sec-01",
			DisplayCode:    "4321",
			DownloadURL:    "https://example.com/sec.pdf",
			SHA256Checksum: strings.Repeat("a", 64),
			TotalPages:     2,
			TotalSheets:    1,
			Copies:         1,
			Duplex:         contracts.DuplexLongEdge,
			StartFromPage:  1,
		},
		Status:     contracts.JobStatusNormalized,
		PricePaise: 500,
	}); err != nil {
		t.Fatalf("seed order: %v", err)
	}

	// 4. Apply the reviewed security hardening migration
	migrationSQL := loadMigrationSQL(t, "deploy/supabase/migrations/20261205_supabase_security_hardening.sql")
	execMust(t, db, ctx, migrationSQL)

	// 5. Verify existing application records survive hardening
	p, err := s.GetPricing(ctx)
	if err != nil || p.BWSimplexPricePaise != 300 {
		t.Fatalf("existing pricing did not survive hardening: err=%v p=%+v", err, p)
	}
	gotOrder, err := s.GetOrder(ctx, orderID)
	if err != nil || gotOrder == nil || gotOrder.OrderID != orderID {
		t.Fatalf("existing order did not survive hardening: err=%v order=%+v", err, gotOrder)
	}

	// 6. Verify RLS enabled, zero policies, and zero effective privileges for anon/authenticated across all canonical tables
	var policyCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM pg_policies WHERE schemaname = 'public'").Scan(&policyCount); err != nil {
		t.Fatalf("query pg_policies: %v", err)
	}
	if policyCount != 0 {
		t.Fatalf("expected 0 RLS policies in public schema, got %d", policyCount)
	}

	for _, tbl := range allCanonicalTables {
		var rls bool
		if err := db.QueryRowContext(ctx, "SELECT relrowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname='public' AND c.relname=$1", tbl).Scan(&rls); err != nil {
			t.Fatalf("query RLS for %s: %v", tbl, err)
		}
		if !rls {
			t.Fatalf("expected RLS enabled on %s", tbl)
		}

		for _, role := range []string{"anon", "authenticated"} {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
				var hasPriv bool
				if err := db.QueryRowContext(ctx, "SELECT has_table_privilege($1, $2, $3)", role, "public."+tbl, priv).Scan(&hasPriv); err != nil {
					t.Fatalf("has_table_privilege(%s, %s, %s): %v", role, tbl, priv, err)
				}
				if hasPriv {
					t.Fatalf("role %s unexpectedly has effective %s privilege on public.%s", role, priv, tbl)
				}
			}
		}
	}

	// 7. Execute explicit SELECT, INSERT, UPDATE, DELETE, TRUNCATE denial tests asserting SQLSTATE 42501
	denialStmts := []struct {
		op   string
		stmt string
	}{
		{"SELECT", "SELECT COUNT(*) FROM public.orders"},
		{"INSERT", "INSERT INTO public.payment_webhooks (webhook_id, received_at_ns) VALUES ('evil', 1)"},
		{"UPDATE", "UPDATE public.pricing SET bw_simplex_price_paise = 1"},
		{"DELETE", "DELETE FROM public.orders"},
		{"TRUNCATE", "TRUNCATE TABLE public.orders"},
	}
	for _, role := range []string{"anon", "authenticated"} {
		for _, tc := range denialStmts {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE "+role); err != nil {
				_ = tx.Rollback()
				t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
			}
			_, execErr := tx.ExecContext(ctx, tc.stmt)
			assertInsufficientPrivilege(t, execErr, fmt.Sprintf("role %s %s", role, tc.op))
			_ = tx.Rollback()
		}
	}

	// 8. Reapplying the security migration is idempotent and safe
	execMust(t, db, ctx, migrationSQL)

	// 9. Future table and sequence creation does NOT restore unintended access
	suffix := time.Now().UnixNano()
	futureTable := fmt.Sprintf("future_audit_tbl_%d", suffix)
	futureSeq := fmt.Sprintf("future_audit_seq_%d", suffix)
	execMust(t, db, ctx, fmt.Sprintf("CREATE TABLE public.%s (id TEXT PRIMARY KEY)", futureTable))
	execMust(t, db, ctx, fmt.Sprintf("CREATE SEQUENCE public.%s", futureSeq))
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS public.%s", futureTable))
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP SEQUENCE IF EXISTS public.%s", futureSeq))
	})

	for _, role := range []string{"anon", "authenticated"} {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
			var hasPriv bool
			if err := db.QueryRowContext(ctx, "SELECT has_table_privilege($1, $2, $3)", role, "public."+futureTable, priv).Scan(&hasPriv); err != nil {
				t.Fatalf("has_table_privilege on future table: %v", err)
			}
			if hasPriv {
				t.Fatalf("role %s unexpectedly has %s on future table %s", role, priv, futureTable)
			}
		}
		var hasSeqUsage bool
		if err := db.QueryRowContext(ctx, "SELECT has_sequence_privilege($1, $2, 'USAGE')", role, "public."+futureSeq).Scan(&hasSeqUsage); err != nil {
			t.Fatalf("has_sequence_privilege on future seq: %v", err)
		}
		if hasSeqUsage {
			t.Fatalf("role %s unexpectedly has USAGE on future sequence %s", role, futureSeq)
		}
	}
	// Clean up future objects before testing unexpected-object preflight
	execMust(t, db, ctx, fmt.Sprintf("DROP TABLE public.%s", futureTable))
	execMust(t, db, ctx, fmt.Sprintf("DROP SEQUENCE public.%s", futureSeq))

	// 10. Unexpected-object regression: only the deliberately introduced unreviewed table causes failure
	unreviewedTbl := fmt.Sprintf("unreviewed_rogue_%d", suffix)
	execMust(t, db, ctx, fmt.Sprintf("CREATE TABLE public.%s (id TEXT PRIMARY KEY)", unreviewedTbl))
	if _, err := db.ExecContext(ctx, migrationSQL); err == nil {
		_, _ = db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS public.%s", unreviewedTbl))
		t.Fatalf("expected security migration to fail closed when unreviewed table %s exists", unreviewedTbl)
	}
	execMust(t, db, ctx, fmt.Sprintf("DROP TABLE public.%s", unreviewedTbl))
	execMust(t, db, ctx, migrationSQL)

	// 11. Failed initialization/hardening transaction leaves zero partially created exposed tables
	rollbackDBName := fmt.Sprintf("xeroxgo_rollback_sec_%d", suffix)
	execMust(t, db, ctx, fmt.Sprintf("CREATE DATABASE %s", rollbackDBName))
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s", rollbackDBName))
	})
	rollbackURI := replacePostgresDBName(t, pgURI, rollbackDBName)
	if _, err := openStore(rollbackURI, func(tx *sql.Tx) error {
		return errors.New("injected hardening failure")
	}); err == nil {
		t.Fatalf("expected openStore with injected pre-commit failure to fail")
	}

	rbVerifyStore, err := sql.Open("pgx", rollbackURI)
	if err != nil {
		t.Fatalf("open rollback verify db: %v", err)
	}
	defer rbVerifyStore.Close()
	var partialTables int
	if err := rbVerifyStore.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
	`).Scan(&partialTables); err != nil {
		t.Fatalf("check rollback partial tables: %v", err)
	}
	if partialTables != 0 {
		t.Fatalf("expected 0 tables after rolled-back Open(), found %d", partialTables)
	}
	_ = rbVerifyStore.Close()

	// 12. Fresh initialization with permissive Supabase-style default ACLs & concurrent Open() calls
	freshDBName := fmt.Sprintf("xeroxgo_fresh_sec_%d", suffix)
	execMust(t, db, ctx, fmt.Sprintf("CREATE DATABASE %s", freshDBName))
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s", freshDBName))
	})
	freshURI := replacePostgresDBName(t, pgURI, freshDBName)

	// Seed permissive Supabase-style default ACLs inside the fresh database BEFORE calling Open()
	freshRawDB, err := sql.Open("pgx", freshURI)
	if err != nil {
		t.Fatalf("open fresh raw db: %v", err)
	}
	execMust(t, freshRawDB, ctx, `
GRANT USAGE ON SCHEMA public TO anon, authenticated;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public GRANT ALL ON TABLES TO anon, authenticated;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public GRANT ALL ON SEQUENCES TO anon, authenticated;
ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public GRANT ALL ON FUNCTIONS TO anon, authenticated;
`)
	_ = freshRawDB.Close()

	// Run repeated and concurrent Open() calls
	const concurrentOpens = 4
	var wg sync.WaitGroup
	openErrs := make(chan error, concurrentOpens)
	stores := make(chan *Store, concurrentOpens)
	start := make(chan struct{})
	for i := 0; i < concurrentOpens; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			st, err := Open(freshURI)
			if err != nil {
				openErrs <- err
				return
			}
			stores <- st
		}()
	}
	close(start)
	wg.Wait()
	close(openErrs)
	close(stores)

	for err := range openErrs {
		t.Fatalf("concurrent Open(%s) failed: %v", freshDBName, err)
	}
	var freshStore *Store
	for st := range stores {
		if freshStore == nil {
			freshStore = st
		} else {
			_ = st.Close()
		}
	}
	if freshStore == nil {
		t.Fatalf("expected at least one opened Store")
	}
	defer freshStore.Close()

	var freshUnhardened int
	if err := freshStore.db.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND c.relrowsecurity = false
	`).Scan(&freshUnhardened); err != nil {
		t.Fatalf("check fresh RLS: %v", err)
	}
	if freshUnhardened != 0 {
		t.Fatalf("expected all freshly initialized tables to have RLS enabled, found %d without RLS", freshUnhardened)
	}
	for _, role := range []string{"anon", "authenticated", "public"} {
		for _, tbl := range []string{"orders", "staff_users", "staff_sessions", "kiosks", "attendant_kiosks", "kiosk_maintenance", "document_artifacts", "customer_drafts", "draft_documents", "draft_upload_attempts", "draft_submissions", "draft_source_pdfs"} {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
				var hasPriv bool
				if err := freshStore.db.QueryRowContext(ctx, "SELECT has_table_privilege($1, $2, $3)", role, "public."+tbl, priv).Scan(&hasPriv); err != nil {
					t.Fatalf("check fresh privilege (%s, %s, %s): %v", role, tbl, priv, err)
				}
				if hasPriv {
					t.Fatalf("expected fresh initialization to deny %s to %s on public.%s", priv, role, tbl)
				}
			}
		}
	}
	for _, legacyTbl := range []string{"public.admin_users", "public.admin_sessions"} {
		var reg sql.NullString
		if err := freshStore.db.QueryRowContext(ctx, "SELECT to_regclass($1)", legacyTbl).Scan(&reg); err != nil {
			t.Fatalf("check legacy table %s: %v", legacyTbl, err)
		}
		if reg.Valid {
			t.Fatalf("expected legacy table %s NOT to be created on fresh startup, got %q", legacyTbl, reg.String)
		}
	}

	// Verify normal backend operations remain functional on the fresh hardened store
	if err := freshStore.SetDetailedPricing(ctx, 300, 500, 800, 1000, false); err != nil {
		t.Fatalf("fresh SetDetailedPricing: %v", err)
	}
	if fp, err := freshStore.GetPricing(ctx); err != nil || fp.BWSimplexPricePaise != 300 {
		t.Fatalf("fresh GetPricing: err=%v p=%+v", err, fp)
	}
}

func TestPostgresSecurity_C1LegacyCutoverAndRollback(t *testing.T) {
	base := getTestPostgresStore(t)
	ctx := context.Background()
	pgURI := os.Getenv("XEROXGO_TEST_POSTGRES_URL")
	if pgURI == "" {
		pgURI = os.Getenv("POSTGRES_TEST_URL")
	}

	suffix := time.Now().UnixNano()
	legacyDBName := fmt.Sprintf("xeroxgo_c1_cutover_%d", suffix)
	execMust(t, base.db, ctx, fmt.Sprintf("CREATE DATABASE %s", legacyDBName))
	t.Cleanup(func() {
		_, _ = base.db.ExecContext(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s", legacyDBName))
	})

	legacyURI := replacePostgresDBName(t, pgURI, legacyDBName)
	db, err := sql.Open("pgx", legacyURI)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer db.Close()

	// Seed pre-cutover legacy schema (with admin_users and admin_sessions) + genuine bcrypt hash.
	const adminPassword = "CutoverAdminPassword!2026"
	bcryptBytes, err := bcrypt.GenerateFromPassword([]byte(adminPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("generate bcrypt hash: %v", err)
	}
	expectedHash := string(bcryptBytes)

	execMust(t, db, ctx, `
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN CREATE ROLE anon NOLOGIN; END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN CREATE ROLE authenticated NOLOGIN; END IF;
END $$;
CREATE TABLE public.admin_users (
    username TEXT PRIMARY KEY,
    password_hash TEXT NOT NULL,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL
);
CREATE TABLE public.admin_sessions (
    token_hash TEXT PRIMARY KEY,
    username TEXT NOT NULL REFERENCES public.admin_users(username) ON DELETE CASCADE,
    expires_at_ns BIGINT NOT NULL,
    created_at_ns BIGINT NOT NULL
);`)
	if _, err := db.ExecContext(ctx, `INSERT INTO public.admin_users (username, password_hash, created_at_ns, updated_at_ns) VALUES ('admin', $1, 100, 100);`, expectedHash); err != nil {
		t.Fatalf("insert legacy admin_users: %v", err)
	}
	execMust(t, db, ctx, `INSERT INTO public.admin_sessions (token_hash, username, expires_at_ns, created_at_ns) VALUES ('legacy-session-token-hash', 'admin', 999999999999999999, 100);`)

	// 1. Apply Package S hardening migration first.
	sMigrationSQL := loadMigrationSQL(t, "deploy/supabase/migrations/20261205_supabase_security_hardening.sql")
	execMust(t, db, ctx, sMigrationSQL)

	// 2. Verify failed C1 cutover (conflicting row in staff_users) rolls back safely without dropping admin_users/admin_sessions
	// or leaving any partially created target tables (staff_sessions, kiosks, attendant_kiosks).
	execMust(t, db, ctx, `
CREATE TABLE public.staff_users (
    username TEXT PRIMARY KEY,
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('ADMIN', 'ATTENDANT')),
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL
);
INSERT INTO public.staff_users (username, password_hash, role, enabled, created_at_ns, updated_at_ns)
VALUES ('admin', 'conflicting-hash', 'ATTENDANT', 1, 200, 200);
`)
	c1MigrationSQL := loadMigrationSQL(t, "deploy/supabase/migrations/20261205_staff_auth_kiosk_registry.sql")
	if _, err := db.ExecContext(ctx, c1MigrationSQL); err == nil {
		t.Fatal("expected C1 cutover migration to fail and roll back on conflicting staff_users row")
	}
	for _, legacyTbl := range []string{"public.admin_users", "public.admin_sessions"} {
		var reg sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT to_regclass($1)", legacyTbl).Scan(&reg); err != nil || !reg.Valid {
			t.Fatalf("expected %s preserved after rolled-back cutover, got valid=%v err=%v", legacyTbl, reg.Valid, err)
		}
	}
	var intactHash string
	if err := db.QueryRowContext(ctx, "SELECT password_hash FROM public.admin_users WHERE username='admin'").Scan(&intactHash); err != nil || intactHash != expectedHash {
		t.Fatalf("expected legacy admin_users row intact after rollback, got hash=%q err=%v", intactHash, err)
	}
	var intactSess string
	if err := db.QueryRowContext(ctx, "SELECT token_hash FROM public.admin_sessions WHERE username='admin'").Scan(&intactSess); err != nil || intactSess != "legacy-session-token-hash" {
		t.Fatalf("expected legacy admin_sessions row intact after rollback, got token=%q err=%v", intactSess, err)
	}
	for _, partialTbl := range []string{"public.staff_sessions", "public.kiosks", "public.attendant_kiosks"} {
		var reg sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT to_regclass($1)", partialTbl).Scan(&reg); err != nil || reg.Valid {
			t.Fatalf("expected target table %s NOT to survive rolled-back cutover, got valid=%v err=%v", partialTbl, reg.Valid, err)
		}
	}

	// Remove the artificial conflict and run the explicit S-then-C1-then-C2 cutover cleanly.
	execMust(t, db, ctx, "DROP TABLE public.staff_users;")
	execMust(t, db, ctx, c1MigrationSQL)
	c2MigrationSQL := loadMigrationSQL(t, "deploy/supabase/migrations/20261205_attendant_maintenance.sql")
	execMust(t, db, ctx, c2MigrationSQL)

	// 3. Verify administrator credentials preserved, legacy tables dropped, and all 4 new tables secured.
	var preservedHash, preservedRole string
	var preservedEnabled int
	if err := db.QueryRowContext(ctx, "SELECT password_hash, role, enabled FROM public.staff_users WHERE username='admin'").Scan(&preservedHash, &preservedRole, &preservedEnabled); err != nil {
		t.Fatalf("query preserved admin: %v", err)
	}
	if preservedHash != expectedHash || preservedRole != "ADMIN" || preservedEnabled != 1 {
		t.Fatalf("unexpected preserved admin row: hash=%q role=%q enabled=%d", preservedHash, preservedRole, preservedEnabled)
	}
	for _, legacyTbl := range []string{"public.admin_users", "public.admin_sessions"} {
		var reg sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT to_regclass($1)", legacyTbl).Scan(&reg); err != nil || reg.Valid {
			t.Fatalf("expected legacy table %s dropped after cutover, got valid=%v err=%v", legacyTbl, reg.Valid, err)
		}
	}
	var sessCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM public.staff_sessions").Scan(&sessCount); err != nil || sessCount != 0 {
		t.Fatalf("expected 0 sessions after cutover revocation, got count=%d err=%v", sessCount, err)
	}
	for _, tbl := range []string{"staff_users", "staff_sessions", "kiosks", "attendant_kiosks", "kiosk_maintenance"} {
		var rls bool
		if err := db.QueryRowContext(ctx, "SELECT relrowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname=$1", tbl).Scan(&rls); err != nil || !rls {
			t.Fatalf("expected RLS enabled on %s after cutover, got rls=%v err=%v", tbl, rls, err)
		}
		for _, role := range []string{"anon", "authenticated", "public"} {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
				var hasPriv bool
				if err := db.QueryRowContext(ctx, "SELECT has_table_privilege($1, $2, $3)", role, "public."+tbl, priv).Scan(&hasPriv); err != nil || hasPriv {
					t.Fatalf("expected %s denied %s on public.%s, got hasPriv=%v err=%v", role, priv, tbl, hasPriv, err)
				}
			}
		}
	}

	// 4. Subsequent Open() startup does NOT recreate legacy admin tables, and canonical LoginStaff succeeds.
	postStore, err := Open(legacyURI)
	if err != nil {
		t.Fatalf("subsequent Open() after C1 cutover failed: %v", err)
	}
	defer postStore.Close()
	for _, legacyTbl := range []string{"public.admin_users", "public.admin_sessions"} {
		var reg sql.NullString
		if err := postStore.db.QueryRowContext(ctx, "SELECT to_regclass($1)", legacyTbl).Scan(&reg); err != nil || reg.Valid {
			t.Fatalf("subsequent Open() must not recreate %s, got valid=%v err=%v", legacyTbl, reg.Valid, err)
		}
	}
	staffUser, token, _, err := postStore.LoginStaff(ctx, "admin", adminPassword)
	if err != nil || staffUser == nil {
		t.Fatalf("expected canonical LoginStaff with migrated admin credentials to succeed, got user=%+v err=%v", staffUser, err)
	}
	if staffUser.Role != "ADMIN" || !staffUser.Enabled || token == "" {
		t.Fatalf("expected enabled ADMIN user and non-empty token after cutover, got user=%+v tokenEmpty=%v", staffUser, token == "")
	}
}
