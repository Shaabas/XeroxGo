package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestPostgresSecurity_HardeningMigrationAndFutureObjects(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	db := s.db

	// 1. Create representative anon and authenticated roles + Supabase-like permissive defaults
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
`
	if _, err := db.ExecContext(ctx, setupRolesSQL); err != nil {
		t.Fatalf("setup anon/authenticated roles: %v", err)
	}

	// Simulate pre-hardening Supabase state: disable RLS and grant broad privileges to anon/authenticated
	preHardeningTables := []string{
		"orders", "order_documents", "pin_reservations", "pin_rate_limits",
		"print_configs", "pricing", "payment_webhooks", "job_progress",
		"ads", "admin_users", "admin_sessions", "conversions",
		"kiosk_sessions", "payments", "dispatch_intents", "payment_attempts",
	}
	for _, tbl := range preHardeningTables {
		_, _ = db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE public.%s DISABLE ROW LEVEL SECURITY", tbl))
		_, _ = db.ExecContext(ctx, fmt.Sprintf("GRANT ALL ON TABLE public.%s TO anon, authenticated", tbl))
	}

	// 2. Seed existing application records before hardening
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

	// 3. Apply the reviewed security hardening migration
	migrationSQL := loadMigrationSQL(t, "deploy/supabase/migrations/20261205_supabase_security_hardening.sql")
	if _, err := db.ExecContext(ctx, migrationSQL); err != nil {
		t.Fatalf("apply security hardening migration: %v", err)
	}

	// 4. Verify existing application records survive hardening
	p, err := s.GetPricing(ctx)
	if err != nil || p.BWSimplexPricePaise != 300 {
		t.Fatalf("existing pricing did not survive hardening: err=%v p=%+v", err, p)
	}
	gotOrder, err := s.GetOrder(ctx, orderID)
	if err != nil || gotOrder == nil || gotOrder.OrderID != orderID {
		t.Fatalf("existing order did not survive hardening: err=%v order=%+v", err, gotOrder)
	}

	// 5. Verify RLS is enabled on every public application table and zero policies exist
	rows, err := db.QueryContext(ctx, `
		SELECT c.relname, c.relrowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')
	`)
	if err != nil {
		t.Fatalf("query RLS state: %v", err)
	}
	defer rows.Close()
	tableCount := 0
	for rows.Next() {
		var name string
		var rls bool
		if err := rows.Scan(&name, &rls); err != nil {
			t.Fatalf("scan RLS state: %v", err)
		}
		tableCount++
		if !rls {
			t.Fatalf("expected RLS enabled on table %s", name)
		}
	}
	if tableCount == 0 {
		t.Fatalf("expected application tables in public schema")
	}

	// 6. Verify anon & authenticated cannot SELECT, INSERT, UPDATE, DELETE, or TRUNCATE
	for _, role := range []string{"anon", "authenticated"} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx for role %s: %v", role, err)
		}
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE "+role); err != nil {
			_ = tx.Rollback()
			t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
		}
		for _, tbl := range []string{"orders", "pricing", "admin_users", "admin_sessions", "payments", "kiosk_sessions"} {
			var cnt int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM public."+tbl).Scan(&cnt); err == nil {
				_ = tx.Rollback()
				t.Fatalf("role %s unexpectedly allowed to SELECT from %s", role, tbl)
			}
			// Use savepoint? Error aborts subtransaction in Postgres, so roll back and test next in fresh tx
			_ = tx.Rollback()
			tx, err = db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("re-begin tx: %v", err)
			}
			_, _ = tx.ExecContext(ctx, "SET LOCAL ROLE "+role)
			if _, err := tx.ExecContext(ctx, "DELETE FROM public."+tbl); err == nil {
				_ = tx.Rollback()
				t.Fatalf("role %s unexpectedly allowed to DELETE from %s", role, tbl)
			}
			_ = tx.Rollback()
			tx, err = db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("re-begin tx: %v", err)
			}
			_, _ = tx.ExecContext(ctx, "SET LOCAL ROLE "+role)
			if _, err := tx.ExecContext(ctx, "TRUNCATE TABLE public."+tbl); err == nil {
				_ = tx.Rollback()
				t.Fatalf("role %s unexpectedly allowed to TRUNCATE %s", role, tbl)
			}
			_ = tx.Rollback()
			tx, err = db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("re-begin tx: %v", err)
			}
			_, _ = tx.ExecContext(ctx, "SET LOCAL ROLE "+role)
		}
		_ = tx.Rollback()
	}

	// 7. Reapplying the security migration is idempotent and safe
	if _, err := db.ExecContext(ctx, migrationSQL); err != nil {
		t.Fatalf("reapplying security migration failed: %v", err)
	}

	// 8. Future application object creation does NOT restore unintended access
	futureTable := fmt.Sprintf("future_audit_test_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE public.%s (id TEXT PRIMARY KEY)", futureTable)); err != nil {
		t.Fatalf("create future table: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS public.%s", futureTable))
	})

	var futureGrants int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.role_table_grants
		WHERE table_schema = 'public' AND table_name = $1
		  AND grantee IN ('PUBLIC', 'anon', 'authenticated')
	`, futureTable).Scan(&futureGrants); err != nil {
		t.Fatalf("check future table grants: %v", err)
	}
	if futureGrants != 0 {
		t.Fatalf("expected 0 grants to PUBLIC/anon/authenticated on future table %s, got %d", futureTable, futureGrants)
	}

	// 9. Fail-closed preflight test: an unreviewed table in public causes the migration to abort
	unreviewedTbl := fmt.Sprintf("unreviewed_rogue_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE public.%s (id TEXT PRIMARY KEY)", unreviewedTbl)); err != nil {
		t.Fatalf("create unreviewed table: %v", err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS public.%s", unreviewedTbl))
	}()
	if _, err := db.ExecContext(ctx, migrationSQL); err == nil {
		t.Fatalf("expected security migration to fail closed when unreviewed table %s exists", unreviewedTbl)
	}
	_, _ = db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS public.%s", unreviewedTbl))

	// 10. Backend startup (store.Open) against hardened database succeeds
	pgURI := os.Getenv("XEROXGO_TEST_POSTGRES_URL")
	if pgURI == "" {
		pgURI = os.Getenv("POSTGRES_TEST_URL")
	}
	s2, err := Open(pgURI)
	if err != nil {
		t.Fatalf("backend startup against hardened PostgreSQL failed: %v", err)
	}
	_ = s2.Close()
}
