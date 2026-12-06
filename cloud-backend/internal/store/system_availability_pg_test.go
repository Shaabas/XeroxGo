package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

// TestDispatchRecovery_Postgres exercises stale-SENT recovery and AuthorizeAndMarkDispatchSent
// status allowlisting against live PostgreSQL when XEROXGO_TEST_POSTGRES_URL or POSTGRES_TEST_URL is set.
func TestDispatchRecovery_Postgres(t *testing.T) {
	pgURI := strings.TrimSpace(os.Getenv("XEROXGO_TEST_POSTGRES_URL"))
	if pgURI == "" {
		pgURI = strings.TrimSpace(os.Getenv("POSTGRES_TEST_URL"))
	}
	if pgURI == "" {
		t.Log("[UNVERIFIED] Disposable PostgreSQL test database not configured (XEROXGO_TEST_POSTGRES_URL / POSTGRES_TEST_URL not set). Live PostgreSQL dispatch recovery tests skipped.")
		t.Skip("skipping live Postgres dispatch recovery tests (XEROXGO_TEST_POSTGRES_URL/POSTGRES_TEST_URL not set)")
	}

	st, err := Open(pgURI)
	if err != nil {
		t.Fatalf("Open(postgres): %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	suffix := now.Format("150405000000")
	kioskID := "kiosk-pg-rec-" + suffix
	ordID := "ord-pg-rec-" + suffix
	jobID := "job-pg-rec-" + suffix

	cmd := contracts.PrintJobCommand{
		JobID:          jobID,
		OrderID:        ordID,
		DocumentIndex:  0,
		TotalDocuments: 1,
		KioskID:        kioskID,
		DisplayCode:    "8811",
		DownloadURL:    "https://example.com/" + jobID + ".pdf",
		SHA256Checksum: "deadbeef",
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}
	if err := createTestOrderWithPaperCheck(ctx, st, Order{
		OrderID:      ordID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   300,
		TotalPages:   1,
		TotalSheets:  1,
		ColorMode:    "BW",
		PINExpiresAt: now.Add(10 * time.Minute),
		Documents: []OrderDocument{{
			JobID: jobID, OrderID: ordID, DocumentIndex: 0,
			OriginalFilename: "doc.pdf", DownloadURL: cmd.DownloadURL, SHA256Checksum: "deadbeef",
			Duplex: contracts.DuplexSimplex, ColorMode: "BW", TotalPages: 1, TotalSheets: 1, Copies: 1, PricePaise: 300,
		}},
		Command:   cmd,
		CreatedAt: now, UpdatedAt: now,
	}, -1); err != nil {
		t.Fatalf("createTestOrderWithPaperCheck: %v", err)
	}
	sess, err := st.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 50, 2*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSessionWithPaperCheck: %v", err)
	}
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
		OrderID: ordID, PaymentID: "pay-" + ordID, KioskID: kioskID, SessionID: sess.SessionID,
		Provider: "DEMO", Status: "captured", AmountPaise: 300,
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch: %v", err)
	}

	// Mark SENT via AuthorizeAndMarkDispatchSent
	if err := st.AuthorizeAndMarkDispatchSent(ctx, ordID, jobID, kioskID, true, func() error { return nil }); err != nil {
		t.Fatalf("AuthorizeAndMarkDispatchSent: %v", err)
	}

	// Future cutoff resets stale SENT -> PENDING
	affected, err := st.ResetStaleUnacknowledgedDispatchIntents(ctx, kioskID, time.Now().UTC().Add(time.Second).UnixNano())
	if err != nil {
		t.Fatalf("ResetStaleUnacknowledgedDispatchIntents: %v", err)
	}
	if affected != 1 {
		t.Fatalf("expected 1 row reset in Postgres, got %d", affected)
	}

	// Acknowledge -> subsequent stale sweeps must reset 0 rows and AuthorizeAndMarkDispatchSent must reject
	if err := st.MarkDispatchIntentAcknowledgedForKiosk(ctx, kioskID, jobID); err != nil {
		t.Fatalf("MarkDispatchIntentAcknowledgedForKiosk: %v", err)
	}
	affectedAfter, err := st.ResetStaleUnacknowledgedDispatchIntents(ctx, kioskID, time.Now().UTC().Add(time.Minute).UnixNano())
	if err != nil || affectedAfter != 0 {
		t.Fatalf("expected 0 rows reset after ack, got %d err=%v", affectedAfter, err)
	}
	called := false
	if err := st.AuthorizeAndMarkDispatchSent(ctx, ordID, jobID, kioskID, true, func() error {
		called = true
		return nil
	}); err == nil || called {
		t.Fatalf("expected ACKNOWLEDGED intent rejected before sendFn, err=%v called=%v", err, called)
	}
}
