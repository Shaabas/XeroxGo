package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestD21_PG_CleanupVsClaimCaptureAndStaleTimestamps(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()
	kioskID := fmt.Sprintf("kiosk-pg-d21-%d", suffix)
	base := time.Now().UTC().Truncate(time.Second)
	pinExp := base.Add(10 * time.Minute)

	// 1. Concurrent cleanup vs claim under PG advisory locks (22616 -> 22615)
	ordID := fmt.Sprintf("ord_pg_conc_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordID, kioskID, "7171", pinExp)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var delPending []DocumentArtifact
	var delErr, claimErr error
	go func() {
		defer wg.Done()
		<-start
		delPending, _, delErr = s.AuthorizeOrderArtifactDeletion(ctx, ordID, pinExp.Add(1*time.Second))
	}()
	go func() {
		defer wg.Done()
		<-start
		_, claimErr = s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 100, 120*time.Second, pinExp.Add(-1*time.Second))
	}()
	close(start)
	wg.Wait()

	if delErr != nil {
		t.Fatalf("PG AuthorizeOrderArtifactDeletion error: %v", delErr)
	}
	if len(delPending) == 1 && claimErr == nil {
		t.Fatal("PG invariant violated: both deletion authorization and claim succeeded concurrently")
	}

	// 2. Stale pre-expiry timestamp after deletion authorization rejects claim and new capture
	ordStale := fmt.Sprintf("ord_pg_stale_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordStale, kioskID, "7272", pinExp)
	pending, _, err := s.AuthorizeOrderArtifactDeletion(ctx, ordStale, pinExp.Add(1*time.Second))
	if err != nil || len(pending) != 1 {
		t.Fatalf("PG AuthorizeOrderArtifactDeletion(ordStale) failed: pending=%d err=%v", len(pending), err)
	}
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordStale, 100, 120*time.Second, pinExp.Add(-5*time.Second)); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("PG expected ErrArtifactUnavailable for stale claim, got %v", err)
	}
	if _, err := s.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
		PaymentID:   fmt.Sprintf("pay_pg_stale_%d", suffix),
		OrderID:     ordStale,
		KioskID:     kioskID,
		AmountPaise: 500,
		Status:      "CAPTURED",
		Provider:    "mock",
	}, pinExp.Add(-5*time.Second)); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("PG expected ErrArtifactUnavailable for stale capture, got %v", err)
	}
}

func TestD21_PG_MissingAndPartialArtifactSetsRejected(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()
	kioskID := fmt.Sprintf("kiosk-pg-part-%d", suffix)
	now := time.Now().UTC()

	// Order with 2 documents, but only 1 artifact registered (partial artifact set)
	ordID := fmt.Sprintf("ord_pg_partial_%d", suffix)
	job1 := "job_pg_1_" + ordID
	job2 := "job_pg_2_" + ordID
	ord := Order{
		OrderID:      ordID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   1000,
		TotalPages:   2,
		TotalSheets:  2,
		PINExpiresAt: now.Add(10 * time.Minute),
		Command:      d21PrintJobCommand(job1, kioskID, "7373", ordID),
		Documents: []OrderDocument{
			{
				JobID: job1, OrderID: ordID, DocumentIndex: 0, OriginalFilename: "a.pdf",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/" + ordID + "/jobs/" + job1 + "/pdf",
				SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, PricePaise: 500,
			},
			{
				JobID: job2, OrderID: ordID, DocumentIndex: 1, OriginalFilename: "b.pdf",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/" + ordID + "/jobs/" + job2 + "/pdf",
				SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, PricePaise: 500,
			},
		},
	}
	if err := s.CreateOrder(ctx, ord); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	// Seed only job1 artifact (missing job2)
	key1 := fmt.Sprintf("orders/%s/%s.pdf", ordID, job1)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: key1, Kind: ArtifactKindOrderJobPDF, OwnerID: ordID,
		SizeBytes: 128, SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", OperationID: "op_p1",
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE document_artifacts SET state = ? WHERE object_key = ?`), ArtifactStateAvailable, key1); err != nil {
		t.Fatalf("publish partial artifact: %v", err)
	}

	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 100, 120*time.Second, now); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("PG expected ErrArtifactUnavailable for partial artifact set, got %v", err)
	}
}

func TestD21_PG_ConversionClaimCompletionAndCleanupCoordination(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()
	now := time.Now().UTC()

	convID := fmt.Sprintf("conv_pg_%d", suffix)
	srcKey := fmt.Sprintf("conversions/%s/source", convID)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: srcKey, Kind: ArtifactKindConversionSource, OwnerID: convID,
		SizeBytes: 100, SHA256Checksum: "abc", OperationID: "op_pg_c",
	}); err != nil {
		t.Fatalf("StageArtifact source: %v", err)
	}
	if err := s.CreateConversionWithArtifact(ctx, ConversionJob{
		ID: convID, Token: "tok_pg", OriginalFilename: "doc.docx", FileSize: 100,
		SourceObjectKey: srcKey, CreatedAt: now, ExpiresAt: now.Add(1 * time.Hour),
	}, "op_pg_c"); err != nil {
		t.Fatalf("CreateConversionWithArtifact: %v", err)
	}

	att, err := s.ClaimNextConversionAttempt(ctx, "att_pg_1", 4*time.Minute, now)
	if err != nil || att == nil || att.AttemptID != "att_pg_1" {
		t.Fatalf("PG ClaimNextConversionAttempt failed: att=%+v err=%v", att, err)
	}

	resKey := fmt.Sprintf("conversions/%s/att_pg_1.pdf", convID)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: resKey, Kind: ArtifactKindConversionResult, OwnerID: convID,
		SizeBytes: 200, SHA256Checksum: "def", OperationID: "att_pg_1", LeaseExpiresAt: att.LeaseExpiresAt,
	}); err != nil {
		t.Fatalf("StageArtifact result: %v", err)
	}
	if err := s.CompleteConversionAttempt(ctx, convID, "att_pg_1", resKey, now.Add(10*time.Second)); err != nil {
		t.Fatalf("PG CompleteConversionAttempt failed: %v", err)
	}

	cleaned, err := s.AuthorizeExpiredConversionsCleanup(ctx, now.Add(2*time.Hour))
	if err != nil || cleaned < 1 {
		t.Fatalf("PG AuthorizeExpiredConversionsCleanup failed: cleaned=%d err=%v", cleaned, err)
	}
	resArt, err := s.GetArtifact(ctx, resKey)
	if err != nil || resArt == nil || resArt.State != ArtifactStateDeletePending {
		t.Fatalf("PG expected result artifact DELETE_PENDING after expired cleanup, got %+v err=%v", resArt, err)
	}
}
