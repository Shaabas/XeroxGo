package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func setupAcceptanceTestServer(t *testing.T) (*appServer, http.Handler, string) {
	t.Helper()
	fake := objectstore.NewFakeStore()
	app, _, _ := setupD21AppServer(t, testViewingStore{fake})
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = true
	app.cfg.duplexEnabled = true
	app.cfg.colorEnabled = true

	// Canonical rates: B&W simplex 300, duplex 500; Color simplex 800, duplex 1000
	if err := app.db.SetDetailedPricing(context.Background(), 300, 500, 800, 1000, true); err != nil {
		t.Fatalf("SetDetailedPricing failed: %v", err)
	}

	if err := app.db.BootstrapStaffAdmin(context.Background(), "admin", "adminpassword123"); err != nil {
		t.Fatalf("BootstrapStaffAdmin failed: %v", err)
	}

	_, token, _, err := app.db.LoginStaff(context.Background(), "admin", "adminpassword123")
	if err != nil {
		t.Fatalf("LoginStaff failed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.routes().ServeHTTP)
	mux.HandleFunc("/ws", app.hub.ServeHTTP)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, cancelKiosk := connectKioskWithHealth(t, srv.URL, "kiosk_test", contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        100,
		ConfiguredTrayCapacity: 250,
		InventoryCalibrated:    true,
		ExecutionSafe:          true,
	})
	t.Cleanup(cancelKiosk)

	return app, mux, token
}

func TestCanonicalPricing_AdminPersistenceAndAuthorization(t *testing.T) {
	_, mux, adminToken := setupAcceptanceTestServer(t)

	// 1. GET without auth -> 401
	unauthGet := httptest.NewRequest(http.MethodGet, "/api/admin/pricing", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, unauthGet)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth GET, got %d", rec.Code)
	}

	// 2. PUT without auth -> 401
	unauthPut := httptest.NewRequest(http.MethodPut, "/api/admin/pricing", bytes.NewReader([]byte(`{}`)))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, unauthPut)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth PUT, got %d", rec.Code)
	}

	// 3. PUT with invalid (zero/negative) rates -> 400
	invalidPayload := []byte(`{
		"bw_simplex_price_paise": 0,
		"bw_duplex_price_paise": 500,
		"color_simplex_price_paise": 800,
		"color_duplex_price_paise": 1000,
		"color_enabled": true
	}`)
	badReq := httptest.NewRequest(http.MethodPut, "/api/admin/pricing", bytes.NewReader(invalidPayload))
	badReq.Host = "localhost:8080"
	badReq.Header.Set("Origin", "http://localhost:8080")
	badReq.AddCookie(&http.Cookie{Name: staffSessionCookieName, Value: adminToken})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for zero rate, got %d", rec.Code)
	}

	// 4. PUT valid rates -> 200
	validPayload := []byte(`{
		"bw_simplex_price_paise": 400,
		"bw_duplex_price_paise": 650,
		"color_simplex_price_paise": 900,
		"color_duplex_price_paise": 1200,
		"color_enabled": true
	}`)
	goodReq := httptest.NewRequest(http.MethodPut, "/api/admin/pricing", bytes.NewReader(validPayload))
	goodReq.Host = "localhost:8080"
	goodReq.Header.Set("Origin", "http://localhost:8080")
	goodReq.AddCookie(&http.Cookie{Name: staffSessionCookieName, Value: adminToken})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, goodReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid PUT, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. GET with auth -> verifies persistence
	authGet := httptest.NewRequest(http.MethodGet, "/api/admin/pricing", nil)
	authGet.AddCookie(&http.Cookie{Name: staffSessionCookieName, Value: adminToken})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, authGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for auth GET, got %d", rec.Code)
	}

	var p store.PricingConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("failed to decode admin pricing response: %v", err)
	}
	if p.BWSimplexPricePaise != 400 || p.BWDuplexPricePaise != 650 ||
		p.ColorSimplexPricePaise != 900 || p.ColorDuplexPricePaise != 1200 || !p.ColorEnabled {
		t.Fatalf("unexpected admin pricing values: %+v", p)
	}

	// 6. Public GET /api/pricing returns the updated rates
	pubGet := httptest.NewRequest(http.MethodGet, "/api/pricing", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, pubGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for public GET, got %d", rec.Code)
	}
	var pubP store.PricingConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &pubP); err != nil {
		t.Fatalf("failed to decode public pricing response: %v", err)
	}
	if pubP.BWSimplexPricePaise != 400 || pubP.BWDuplexPricePaise != 650 ||
		pubP.ColorSimplexPricePaise != 900 || pubP.ColorDuplexPricePaise != 1200 {
		t.Fatalf("unexpected public pricing values: %+v", pubP)
	}
}

func TestCanonicalPricing_MissingTariffFailClosed(t *testing.T) {
	app, mux, _ := setupAcceptanceTestServer(t)
	tmpDir := t.TempDir()
	doc1p := createTestPDFWithPages(t, tmpDir, 1)
	doc1Bytes, _ := os.ReadFile(doc1p)

	// Upload and verify a draft document before wiping pricing
	const origin = "https://xeroxgo.example"
	root := doDraftReq(t, mux, http.MethodPost, "/api/drafts", nil, nil, origin)
	if root.Code != http.StatusCreated {
		t.Fatalf("create draft failed: %d %s", root.Code, root.Body.String())
	}
	cookies := root.Result().Cookies()
	var draft struct {
		ID string `json:"draft_id"`
	}
	if err := json.Unmarshal(root.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	docID, _ := addTestDirectDocument(t, mux, cookies, "doc1.pdf", doc1Bytes)
	app.processNextDraftVerification(context.Background())

	// Wipe pricing from database to simulate unconfigured tariff
	if _, err := app.db.DB().Exec("DELETE FROM pricing WHERE id = 1;"); err != nil {
		t.Fatalf("failed to delete pricing: %v", err)
	}

	// 1. Public pricing endpoint must fail closed with 500
	pubReq := httptest.NewRequest(http.MethodGet, "/api/pricing", nil)
	pubRec := httptest.NewRecorder()
	mux.ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for unconfigured public pricing, got %d", pubRec.Code)
	}

	// 2. Draft submission must fail closed when pricing is missing (500/503 or rejected without creating order)
	subBody, _ := json.Marshal(map[string]any{
		"kiosk_id": "kiosk_test",
		"documents": []map[string]any{{
			"document_id": docID,
			"options": map[string]any{
				"copies":          1,
				"duplex":          "SIMPLEX",
				"color_mode":      "BW",
				"pages_per_sheet": 1,
				"orientation":     "AUTO",
			},
		}},
	})
	subReq := httptest.NewRequest(http.MethodPost, origin+"/api/drafts/submissions", bytes.NewReader(subBody))
	subReq.Header.Set("Origin", origin)
	subReq.Header.Set("Idempotency-Key", "idem-missing-tariff-1")
	for _, ck := range cookies {
		subReq.AddCookie(ck)
	}
	subRec := httptest.NewRecorder()
	mux.ServeHTTP(subRec, subReq)
	if subRec.Code == http.StatusAccepted || subRec.Code == http.StatusOK {
		loc := subRec.Header().Get("Location")
		app.processOneDraftSubmission(context.Background())
		pollRec := doDraftReq(t, mux, http.MethodGet, loc, nil, cookies, origin)
		if strings.Contains(pollRec.Body.String(), `"ACCEPTED"`) {
			t.Fatalf("expected missing tariff to fail closed, got ACCEPTED: %s", pollRec.Body.String())
		}
	} else if subRec.Code < 400 {
		t.Fatalf("expected error status for missing tariff draft submit, got %d: %s", subRec.Code, subRec.Body.String())
	}
	var orderCount int
	if err := app.db.DB().QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&orderCount); err != nil {
		t.Fatalf("query orders count: %v", err)
	}
	if orderCount != 0 {
		t.Fatalf("expected 0 orders when pricing is missing, got %d", orderCount)
	}
}

func TestInitPricing_PostgresNeverSeedsEvenInDevMode(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "postgres_sim.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	err = initPricing(ctx, s, true /* isPostgres */, true /* devMode */, true /* isNewSQLite */)
	if err == nil {
		t.Fatalf("expected error from initPricing on Postgres, got nil")
	}

	var count int
	if err := s.DB().QueryRow("SELECT COUNT(1) FROM pricing;").Scan(&count); err != nil {
		t.Fatalf("failed to query pricing count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 pricing rows in Postgres database, got %d", count)
	}
}

func TestInitPricing_FailsClosedOnInvalidExistingRows(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "invalid_rows.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	_, err = s.DB().Exec(`
PRAGMA ignore_check_constraints = ON;
INSERT INTO pricing (id, price_per_sheet_paise, bw_price_per_sheet_paise, color_price_per_sheet_paise,
                     bw_simplex_price_paise, bw_duplex_price_paise,
                     color_simplex_price_paise, color_duplex_price_paise,
                     color_enabled, updated_at_ns)
VALUES (1, 1, 1, 1, 0, 0, 0, 0, 0, 1000);
PRAGMA ignore_check_constraints = OFF;
`)
	if err != nil {
		t.Fatalf("failed to insert invalid pricing row: %v", err)
	}

	err = initPricing(ctx, s, false /* isPostgres */, true /* devMode */, false /* isNewSQLite */)
	if err == nil {
		t.Fatalf("expected initPricing to fail closed on invalid existing rows, got nil")
	}

	var bwSimplex int64
	if err := s.DB().QueryRow("SELECT bw_simplex_price_paise FROM pricing WHERE id = 1;").Scan(&bwSimplex); err != nil {
		t.Fatalf("failed to query bw_simplex: %v", err)
	}
	if bwSimplex != 0 {
		t.Fatalf("invalid row was overwritten with %d, must remain untouched", bwSimplex)
	}
}

func TestInitPricing_FailsClosedOnDatabaseReadError(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "db_error.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err = initPricing(canceledCtx, s, false /* isPostgres */, true /* devMode */, true /* isNewSQLite */)
	if err == nil {
		t.Fatalf("expected initPricing to fail closed on canceled context, got nil")
	}

	_ = s.Close()
	err = initPricing(context.Background(), s, false, true, true)
	if err == nil {
		t.Fatalf("expected initPricing to fail closed on closed database, got nil")
	}
}

func TestInitPricing_PreservesExistingTariffsAndColorEnabled(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "preserve_rates.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	if err := s.SetDetailedPricing(ctx, 450, 650, 950, 1250, true); err != nil {
		t.Fatalf("SetDetailedPricing failed: %v", err)
	}

	if err := initPricing(ctx, s, false /* isPostgres */, true /* devMode */, false /* isNewSQLite */); err != nil {
		t.Fatalf("initPricing returned unexpected error: %v", err)
	}

	p, err := s.GetPricing(ctx)
	if err != nil {
		t.Fatalf("GetPricing failed: %v", err)
	}
	if p.BWSimplexPricePaise != 450 || p.BWDuplexPricePaise != 650 ||
		p.ColorSimplexPricePaise != 950 || p.ColorDuplexPricePaise != 1250 ||
		!p.ColorEnabled {
		t.Fatalf("existing tariffs or color_enabled were modified by initPricing: %+v", p)
	}
}

func TestInitPricing_SeedsOnlyForNewlyCreatedDevSQLite(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "fresh_dev.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()

	if err := initPricing(ctx, s, false /* isPostgres */, false /* devMode */, true /* isNewSQLite */); err == nil {
		t.Fatalf("expected error in production mode for unconfigured pricing, got nil")
	}

	if err := initPricing(ctx, s, false /* isPostgres */, true /* devMode */, true /* isNewSQLite */); err != nil {
		t.Fatalf("expected successful seeding in dev mode, got: %v", err)
	}

	p, err := s.GetPricing(ctx)
	if err != nil {
		t.Fatalf("GetPricing failed: %v", err)
	}
	if p.BWSimplexPricePaise != 300 || p.BWDuplexPricePaise != 500 ||
		p.ColorSimplexPricePaise != 800 || p.ColorDuplexPricePaise != 1000 ||
		p.ColorEnabled != false {
		t.Fatalf("unexpected seeded default rates: %+v", p)
	}

	tmpDir2 := t.TempDir()
	dbPath2 := filepath.Join(tmpDir2, "existing_with_orders.db")
	s2, err := store.Open(dbPath2)
	if err != nil {
		t.Fatalf("failed to open test store 2: %v", err)
	}
	defer s2.Close()

	_, err = s2.DB().Exec(`
INSERT INTO orders (order_id, job_id, kiosk_id, display_code, status, price_paise, created_at_ns, updated_at_ns)
VALUES ('ord-test-1', 'job-test-1', 'kiosk-1', '1234', 'COMPLETED', 500, 1000, 1000);
`)
	if err != nil {
		t.Fatalf("failed to insert test order: %v", err)
	}

	if err := initPricing(ctx, s2, false, true, false /* isNewSQLite */); err == nil {
		t.Fatalf("expected initPricing to fail closed on existing SQLite database with orders, got nil")
	}
}

func TestInitPricing_FailsClosedOnExistingUnconfiguredSQLiteWithoutOrders(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "existing_empty.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	err = initPricing(ctx, s, false /* isPostgres */, true /* devMode */, false /* isNewSQLite */)
	if err == nil {
		t.Fatalf("expected initPricing to fail closed on existing unconfigured SQLite without orders, got nil")
	}

	var count int
	if err := s.DB().QueryRow("SELECT COUNT(1) FROM pricing;").Scan(&count); err != nil {
		t.Fatalf("failed to check pricing count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 rows in pricing, got %d", count)
	}
}

func TestInitPricing_FailsClosedOnOrdersQueryError(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "orders_err.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	if _, err := s.DB().Exec("DROP TABLE orders;"); err != nil {
		t.Fatalf("failed to drop orders table: %v", err)
	}

	err = initPricing(ctx, s, false /* isPostgres */, true /* devMode */, true /* isNewSQLite */)
	if err == nil {
		t.Fatalf("expected initPricing to fail closed when orders query fails, got nil")
	}

	var count int
	if err := s.DB().QueryRow("SELECT COUNT(1) FROM pricing;").Scan(&count); err != nil {
		t.Fatalf("failed to check pricing count: %v", err)
	}
	if count != 0 {
		t.Fatalf("pricing must not be seeded on orders query error, got %d rows", count)
	}
}

// Keep ws import satisfied if needed by shared test patterns; unused check:
var _ = ws.NewHub
